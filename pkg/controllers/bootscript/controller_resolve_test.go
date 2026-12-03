// SPDX-FileCopyrightText: © 2026 OpenCHAMI a Series of LF Projects, LLC
//
// SPDX-License-Identifier: MIT

package bootscript

import (
	"context"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	apiv1 "github.com/openchami/boot-service/apis/boot.openchami.io/v1"
	"github.com/openchami/boot-service/pkg/client"
	"github.com/openchami/fabrica/pkg/resource"
)

// fakeProvider is a node provider that answers one node or one error and
// records what it was asked.
type fakeProvider struct {
	node  *apiv1.Node
	err   error
	asked []string
}

func (f *fakeProvider) ResolveNodeByIdentifier(_ context.Context, identifier string) (*apiv1.Node, error) {
	f.asked = append(f.asked, identifier)
	return f.node, f.err
}

func (f *fakeProvider) HealthCheck(context.Context) error { return nil }

func (f *fakeProvider) GetStats(context.Context) map[string]interface{} { return nil }

// TestGenerateBootScript_ResolvesOnMiss checks that a node missing from the
// store is rendered from the node provider's answer, so a node registered
// since the last sync gets its boot script on its first request, and that a
// failed lookup still answers with the resolution error script.
func TestGenerateBootScript_ResolvesOnMiss(t *testing.T) {
	configs := []apiv1.BootConfiguration{
		{
			Metadata: resource.Metadata{Name: "compute-config"},
			Spec: apiv1.BootConfigurationSpec{
				Groups: []string{"compute"},
				Kernel: "http://files.example.com/vmlinuz",
				Params: "root=/dev/ram0",
			},
		},
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/nodes":
			writeJSONResponse(t, w, []apiv1.Node{}) // the store has no node yet
		case "/bootconfigurations":
			writeJSONResponse(t, w, configs)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	bootClient, err := client.NewClient(server.URL, server.Client(), client.DefaultLogger())
	if err != nil {
		t.Fatalf("failed to create test client: %v", err)
	}

	tests := []struct {
		name       string
		lookupErr  error
		wantKernel bool
	}{
		{name: "lookup finds the node", wantKernel: true},
		{name: "lookup finds nothing", lookupErr: errors.New("not found in HSM"), wantKernel: false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			provider := &fakeProvider{err: tc.lookupErr}
			if tc.lookupErr == nil {
				// Matched by group only: a lookup that dropped the groups
				// would get no configuration.
				provider.node = &apiv1.Node{Spec: apiv1.NodeSpec{
					XName: "x1000c0s0b0n0", NID: 1, BootMAC: "52:54:00:00:00:01", Groups: []string{"compute"},
				}}
			}
			controller := NewBootScriptController(*bootClient, log.New(io.Discard, "", 0))
			controller.missProvider = provider

			script, err := controller.GenerateBootScript(context.Background(), "52:54:00:00:00:01", "")
			if err != nil {
				t.Fatalf("GenerateBootScript returned error: %v", err)
			}
			if len(provider.asked) != 1 || provider.asked[0] != "52:54:00:00:00:01" {
				t.Fatalf("expected one lookup for the requested MAC, got %v", provider.asked)
			}
			if got := strings.Contains(script, "vmlinuz"); got != tc.wantKernel {
				t.Fatalf("kernel in script = %v, want %v; script:\n%s", got, tc.wantKernel, script)
			}
			if !tc.wantKernel && !strings.Contains(script, "Node resolution failed") {
				t.Fatalf("expected the resolution error script, got:\n%s", script)
			}
		})
	}
}
