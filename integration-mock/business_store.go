package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
)

// The journal retains every dedup key; the public history is bounded separately.
// A delivery is acknowledged only after its journal record reaches stable storage.
func (m *mockServer) openBusinessStore(path string) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	ok := false
	defer func() {
		if !ok {
			_ = f.Close()
		}
	}()
	reader := bufio.NewReader(f)
	var offset int64
	for {
		line, readErr := reader.ReadBytes('\n')
		if errors.Is(readErr, io.EOF) {
			// An interrupted append was never acknowledged; discard only its torn tail.
			if len(line) > 0 {
				if err = f.Truncate(offset); err != nil {
					return err
				}
			}
			break
		}
		if readErr != nil {
			return readErr
		}
		var d delivery
		if json.Unmarshal(line, &d) != nil || !d.Mock || d.EventID == "" || d.OrderID == "" {
			return fmt.Errorf("invalid business delivery journal record")
		}
		m.recordBusinessDelivery(d)
		offset += int64(len(line))
	}
	if _, err = f.Seek(0, io.SeekEnd); err != nil {
		return err
	}
	if err = f.Sync(); err != nil {
		return err
	}
	// Persist the initial file's directory entry as well as its contents on Linux.
	if runtime.GOOS != "windows" {
		dir, openErr := os.Open(filepath.Dir(path))
		if openErr != nil {
			return openErr
		}
		err = dir.Sync()
		closeErr := dir.Close()
		if err != nil {
			return err
		}
		if closeErr != nil {
			return closeErr
		}
	}
	m.businessStore = f
	ok = true
	return nil
}

func (m *mockServer) recordBusinessDelivery(d delivery) {
	if m.businessSeen == nil {
		m.businessSeen = make(map[string]bool)
	}
	if m.businessSeen[d.EventID] {
		return
	}
	m.businessSeen[d.EventID] = true
	m.businessDeliveries = append(m.businessDeliveries, d)
	if len(m.businessDeliveries) > 1000 {
		m.businessDeliveries = append([]delivery(nil), m.businessDeliveries[len(m.businessDeliveries)-1000:]...)
	}
}

func (m *mockServer) saveBusinessDelivery(d delivery) error {
	if m.businessStoreErr != nil {
		return m.businessStoreErr
	}
	if m.businessStore != nil {
		data, err := json.Marshal(d)
		if err != nil {
			return err
		}
		_, err = m.businessStore.Write(append(data, '\n'))
		if err == nil {
			err = m.businessStore.Sync()
		}
		if err != nil {
			m.businessStoreErr = err
			return err
		}
	}
	m.recordBusinessDelivery(d)
	return nil
}
