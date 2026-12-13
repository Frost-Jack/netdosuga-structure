package main

import (
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"
)

const sberAPIBase = "https://ecomtest.sberbank.ru/ecomm/gw/partner/api/v1/"
const sberProtocol = "1.1.13"

type sberProvider struct {
	client                                  *http.Client
	username, password, terminal, returnURL string
	identity                                providerIdentity
}

func newSberProviderFromEnv() (paymentProvider, error) {
	values := make(map[string]string)
	for _, key := range []string{"SBER_USERNAME", "SBER_PASSWORD", "SBER_TERMINAL_ID", "SBER_RETURN_URL"} {
		values[key] = os.Getenv(key)
		if values[key] == "" {
			return nil, fmt.Errorf("%s is required for sber-test", key)
		}
	}
	if !regexp.MustCompile(`^[A-Za-z0-9_-]{1,30}$`).MatchString(values["SBER_USERNAME"]) {
		return nil, fmt.Errorf("SBER_USERNAME is invalid")
	}
	if !regexp.MustCompile(`^[ -~]{1,36}$`).MatchString(values["SBER_PASSWORD"]) {
		return nil, fmt.Errorf("SBER_PASSWORD is invalid")
	}
	if !regexp.MustCompile(`^[A-Za-z0-9_]{1,10}$`).MatchString(values["SBER_TERMINAL_ID"]) {
		return nil, fmt.Errorf("SBER_TERMINAL_ID is invalid")
	}
	returnURL, err := url.Parse(values["SBER_RETURN_URL"])
	if err != nil || len(values["SBER_RETURN_URL"]) > 2048 || returnURL.Hostname() == "" || returnURL.User != nil || returnURL.Fragment != "" || (returnURL.Scheme != "https" && returnURL.Scheme != "http") {
		return nil, fmt.Errorf("SBER_RETURN_URL is invalid")
	}
	if returnURL.Scheme == "http" {
		address := net.ParseIP(returnURL.Hostname())
		if returnURL.Hostname() != "localhost" && (address == nil || !address.IsLoopback()) {
			return nil, fmt.Errorf("SBER_RETURN_URL requires HTTPS outside loopback")
		}
	}
	timeout := 10 * time.Second // Bounds a bank call independently of the reconciliation worker.
	if value := os.Getenv("SBER_HTTP_TIMEOUT"); value != "" {
		timeout, err = time.ParseDuration(value)
		if err != nil || timeout <= 0 || timeout > 10*time.Second {
			return nil, fmt.Errorf("SBER_HTTP_TIMEOUT must be positive and at most 10s")
		}
	}
	roots, err := x509.SystemCertPool()
	if err != nil {
		return nil, fmt.Errorf("SBER_CA_FILE: system trust unavailable")
	}
	if path := os.Getenv("SBER_CA_FILE"); path != "" {
		data, readErr := os.ReadFile(path)
		if readErr != nil || !roots.AppendCertsFromPEM(data) {
			return nil, fmt.Errorf("SBER_CA_FILE must contain trusted PEM certificates")
		}
	}
	account := sha256.Sum256([]byte(strings.Join([]string{"sber", "test", sberProtocol, values["SBER_USERNAME"], values["SBER_TERMINAL_ID"]}, "|")))
	p := &sberProvider{
		username: values["SBER_USERNAME"], password: values["SBER_PASSWORD"], terminal: values["SBER_TERMINAL_ID"], returnURL: returnURL.String(),
		identity: providerIdentity{Provider: "sber", Environment: "test", AccountKey: fmt.Sprintf("%x", account)},
		client: &http.Client{Timeout: timeout, Transport: &http.Transport{
			TLSClientConfig:       &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: roots},
			ResponseHeaderTimeout: timeout, ForceAttemptHTTP2: true, DisableCompression: true,
		}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
	}
	return p, nil
}

func (p *sberProvider) Identity() providerIdentity { return p.identity }
