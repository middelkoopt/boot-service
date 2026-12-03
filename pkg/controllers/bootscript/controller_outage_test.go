// SPDX-FileCopyrightText: © 2026 OpenCHAMI a Series of LF Projects, LLC
//
// SPDX-License-Identifier: MIT

package bootscript

import (
	"context"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	apiv1 "github.com/openchami/boot-service/apis/boot.openchami.io/v1"
	"github.com/openchami/boot-service/pkg/client"
	"github.com/openchami/boot-service/pkg/clients/hsm"
	"github.com/openchami/fabrica/pkg/resource"
)

// newOutageController returns a controller whose node store holds
// x1000c0s0b0n0 and whose node provider is the HSM integration against hsmURL.
func newOutageController(t *testing.T, hsmURL string) *BootScriptController {
	t.Helper()
	configs := []apiv1.BootConfiguration{{
		Metadata: resource.Metadata{Name: "compute-config"},
		Spec: apiv1.BootConfigurationSpec{
			Groups: []string{"compute"},
			Kernel: "http://files.example.com/vmlinuz",
			Params: "root=/dev/ram0",
		},
	}}
	stored := []apiv1.Node{{Spec: apiv1.NodeSpec{
		XName: "x1000c0s0b0n0", NID: 1, BootMAC: "52:54:00:00:00:01", Role: "Compute", Groups: []string{"compute"},
	}}}
	store := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/nodes":
			writeJSONResponse(t, w, stored)
		case "/bootconfigurations":
			writeJSONResponse(t, w, configs)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(store.Close)
	bootClient, err := client.NewClient(store.URL, store.Client(), client.DefaultLogger())
	if err != nil {
		t.Fatalf("failed to create test client: %v", err)
	}

	cfg := hsm.DefaultIntegrationConfig()
	cfg.HSMConfig.BaseURL = hsmURL
	cfg.SyncEnabled = false
	provider, err := hsm.NewIntegrationService(cfg, *bootClient, log.New(io.Discard, "", 0))
	if err != nil {
		t.Fatalf("failed to create HSM integration: %v", err)
	}
	controller := NewBootScriptController(*bootClient, log.New(io.Discard, "", 0))
	controller.missProvider = provider
	return controller
}

// TestGenerateBootScript_HSMUnavailable checks that with HSM answering errors,
// a stored node still gets its boot script from the store by MAC, xname and
// NID, and a node the store does not hold gets the resolution error script.
func TestGenerateBootScript_HSMUnavailable(t *testing.T) {
	hsmDown := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
	}))
	t.Cleanup(hsmDown.Close)
	controller := newOutageController(t, hsmDown.URL)

	for _, tc := range []struct {
		id         string
		wantKernel bool
	}{
		{"52:54:00:00:00:01", true},
		{"x1000c0s0b0n0", true},
		{"1", true},
		{"52:54:00:00:00:02", false},
		{"x1000c0s0b1n0", false},
	} {
		script, err := controller.GenerateBootScript(context.Background(), tc.id, "")
		if err != nil {
			t.Fatalf("%s: GenerateBootScript returned error: %v", tc.id, err)
		}
		if got := strings.Contains(script, "vmlinuz"); got != tc.wantKernel {
			t.Fatalf("%s: kernel in script = %v, want %v; script:\n%s", tc.id, got, tc.wantKernel, script)
		}
		if !tc.wantKernel && !strings.Contains(script, "Node resolution failed") {
			t.Fatalf("%s: expected the resolution error script, got:\n%s", tc.id, script)
		}
	}
}
