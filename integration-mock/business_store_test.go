package main

import (
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func sendBusinessFixture(t *testing.T, m *mockServer, id string) {
	t.Helper()
	w := httptest.NewRecorder()
	m.businessEmails(w, httptest.NewRequest("POST", "/mock/business-emails", strings.NewReader(fmt.Sprintf(`{"mock":true,"event_id":%q,"order_id":"fixture-order"}`, id))))
	if w.Code != 200 {
		t.Fatalf("send: status %d", w.Code)
	}
}
func TestBusinessDedupBeyondHistoryWindow(t *testing.T) {
	m := &mockServer{}
	for i := 0; i < 1001; i++ {
		sendBusinessFixture(t, m, fmt.Sprintf("fixture-%04d", i))
	}
	sendBusinessFixture(t, m, "fixture-0000")
	if len(m.businessDeliveries) != 1000 || m.businessDeliveries[999].EventID != "fixture-1000" {
		t.Fatal("evicted event produced another delivery")
	}
}
func TestBusinessDeliverySurvivesRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "deliveries.jsonl")
	m := &mockServer{}
	if err := m.openBusinessStore(path); err != nil {
		t.Fatal(err)
	}
	sendBusinessFixture(t, m, "fixture-restart")
	if err := m.businessStore.Close(); err != nil {
		t.Fatal(err)
	}
	restarted := &mockServer{}
	if err := restarted.openBusinessStore(path); err != nil {
		t.Fatal(err)
	}
	defer restarted.businessStore.Close()
	if len(restarted.businessDeliveries) != 1 {
		t.Fatal("delivery disappeared across restart before redelivery")
	}
	sendBusinessFixture(t, restarted, "fixture-restart")
	if len(restarted.businessDeliveries) != 1 {
		t.Fatal("redelivery produced another effect")
	}
}

func TestBusinessJournalRecoveryAndBoundedHistory(t *testing.T) {
	path := filepath.Join(t.TempDir(), "deliveries.jsonl")
	m := &mockServer{}
	if err := m.openBusinessStore(path); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 1001; i++ {
		sendBusinessFixture(t, m, fmt.Sprintf("fixture-%04d", i))
	}
	if err := m.businessStore.Close(); err != nil {
		t.Fatal(err)
	}
	// An unacknowledged, interrupted final write must not damage prior effects.
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.WriteString(`{"mock":true,"event_id":`); err != nil {
		t.Fatal(err)
	}
	f.Close()
	restarted := &mockServer{}
	if err := restarted.openBusinessStore(path); err != nil {
		t.Fatal(err)
	}
	defer restarted.businessStore.Close()
	sendBusinessFixture(t, restarted, "fixture-0000")
	w := httptest.NewRecorder()
	restarted.businessList(w, httptest.NewRequest("GET", "/mock/business-deliveries", nil))
	var body struct{ Deliveries []delivery }
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if len(body.Deliveries) != 1000 {
		t.Fatal("history bound changed")
	}
	for i, d := range body.Deliveries {
		if d.EventID != fmt.Sprintf("fixture-%04d", i+1) || d.OrderID != "fixture-order" {
			t.Fatal("history order changed after recovery")
		}
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	sendBusinessFixture(t, restarted, "fixture-0000")
	after, err := os.Stat(path)
	if err != nil || after.Size() != info.Size() {
		t.Fatal("duplicate appended a durable effect")
	}
}

func TestBusinessJournalFailsClosed(t *testing.T) {
	m := &mockServer{}
	if err := m.openBusinessStore(filepath.Join(t.TempDir(), "missing", "journal")); err == nil {
		t.Fatal("missing parent accepted")
	}
	path := filepath.Join(t.TempDir(), "journal")
	for _, data := range []string{"invalid\n", "{}\n"} {
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		if err := (&mockServer{}).openBusinessStore(path); err == nil {
			t.Fatal("corruption accepted")
		}
	}
	if err := os.WriteFile(path, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := m.openBusinessStore(path); err != nil {
		t.Fatal(err)
	}
	m.businessStore.Close()
	for i := 0; i < 2; i++ {
		w := httptest.NewRecorder()
		m.businessEmails(w, httptest.NewRequest("POST", "/mock/business-emails", strings.NewReader(`{"mock":true,"event_id":"fixture","order_id":"fixture-order"}`)))
		if w.Code != 503 || len(m.businessDeliveries) != 0 {
			t.Fatal("uncommitted effect acknowledged")
		}
	}
}
