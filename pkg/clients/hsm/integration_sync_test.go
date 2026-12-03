// SPDX-FileCopyrightText: © 2026 OpenCHAMI a Series of LF Projects, LLC
//
// SPDX-License-Identifier: MIT

package hsm

import (
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	v1 "github.com/openchami/boot-service/apis/boot.openchami.io/v1"
	"github.com/openchami/boot-service/pkg/client"
)

// fakeHSM serves one compute node, x1000c0s0b0n0, once discovered is set, the
// way `ochami discover` adds nodes to SMD while the boot service is running.
type fakeHSM struct {
	discovered     atomic.Bool
	componentReads atomic.Int32
}

func (f *fakeHSM) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	switch {
	case r.URL.Path == "/hsm/v2/State/Components":
		f.componentReads.Add(1)
		resp := HSMResponse{Components: []HSMComponent{}}
		if f.discovered.Load() {
			resp.Components = append(resp.Components, HSMComponent{
				ID: "x1000c0s0b0n0", Type: "Node", Role: "Compute", NID: 1,
			})
		}
		_ = json.NewEncoder(w).Encode(resp)
	case r.URL.Path == "/hsm/v2/Inventory/EthernetInterfaces":
		ifaces := []HSMEthernetInterface{}
		if f.discovered.Load() {
			ifaces = append(ifaces, HSMEthernetInterface{
				MACAddress: "52:54:00:00:00:01", ComponentID: "x1000c0s0b0n0", Type: "Node",
			})
		}
		_ = json.NewEncoder(w).Encode(ifaces)
	case r.URL.Path == "/hsm/v2/memberships":
		memberships := []HSMMembership{}
		if f.discovered.Load() {
			memberships = append(memberships, HSMMembership{ID: "x1000c0s0b0n0", GroupLabels: []string{"compute"}})
		}
		_ = json.NewEncoder(w).Encode(memberships)
	case strings.HasPrefix(r.URL.Path, "/hsm/v2/memberships/"):
		id := strings.TrimPrefix(r.URL.Path, "/hsm/v2/memberships/")
		_ = json.NewEncoder(w).Encode(HSMMembership{ID: id, GroupLabels: []string{"compute"}})
	default:
		http.NotFound(w, r)
	}
}

// fakeNodeStore is the boot service's own node API, which the sync writes to.
type fakeNodeStore struct {
	mu    sync.Mutex
	nodes []v1.Node
}

func (f *fakeNodeStore) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/nodes" {
		http.NotFound(w, r)
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	switch r.Method {
	case http.MethodGet:
		_ = json.NewEncoder(w).Encode(f.nodes)
	case http.MethodPost:
		var req client.CreateNodeRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		node := v1.Node{Spec: req.Spec}
		f.nodes = append(f.nodes, node)
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(node)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func (f *fakeNodeStore) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.nodes)
}

func newSyncTestService(t *testing.T, hsmFake http.Handler, store *fakeNodeStore) *IntegrationService {
	t.Helper()
	hsmServer := httptest.NewServer(hsmFake)
	t.Cleanup(hsmServer.Close)
	bootServer := httptest.NewServer(store)
	t.Cleanup(bootServer.Close)

	bootClient, err := client.NewClient(bootServer.URL, bootServer.Client(), client.DefaultLogger())
	if err != nil {
		t.Fatalf("Failed to create boot client: %v", err)
	}
	config := DefaultIntegrationConfig()
	config.HSMConfig.BaseURL = hsmServer.URL // default 5 minute cache expiry
	config.SyncEnabled = false
	service, err := NewIntegrationService(config, *bootClient, log.New(io.Discard, "", 0))
	if err != nil {
		t.Fatalf("Failed to create integration service: %v", err)
	}
	return service
}

// TestSyncNodesFromHSM_DoesNotReuseCachedComponents checks that a sync reads
// HSM afresh, so a node added after the previous sync is created by the next
// one rather than after the 5 minute client cache expires.
func TestSyncNodesFromHSM_DoesNotReuseCachedComponents(t *testing.T) {
	hsmFake := &fakeHSM{}
	store := &fakeNodeStore{}
	service := newSyncTestService(t, hsmFake, store)
	ctx := context.Background()

	if err := service.SyncNodesFromHSM(ctx); err != nil {
		t.Fatalf("first sync: %v", err)
	}
	if store.count() != 0 {
		t.Fatalf("expected no nodes before discovery, got %d", store.count())
	}

	hsmFake.discovered.Store(true)
	if err := service.SyncNodesFromHSM(ctx); err != nil {
		t.Fatalf("second sync: %v", err)
	}
	if store.count() != 1 {
		t.Fatalf("expected the discovered node to be created by the next sync, got %d nodes", store.count())
	}
	if got := hsmFake.componentReads.Load(); got != 2 {
		t.Fatalf("expected each sync to read HSM components, got %d reads", got)
	}
}

// flakyHSM is fakeHSM that can go down, in whole or for one path.
type flakyHSM struct {
	fakeHSM
	down     atomic.Bool
	downPath atomic.Value // string
}

func (f *flakyHSM) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if f.down.Load() {
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
		return
	}
	if p, _ := f.downPath.Load().(string); p != "" && r.URL.Path == p {
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
		return
	}
	f.fakeHSM.ServeHTTP(w, r)
}

// TestSyncNodesFromHSM_HSMDownKeepsStore checks that after a good sync, with HSM
// down in whole or in part, each sync fails and the store keeps the node it had.
func TestSyncNodesFromHSM_HSMDownKeepsStore(t *testing.T) {
	for _, tc := range []struct{ name, path string }{
		{"whole HSM down", ""},
		{"interfaces down", "/hsm/v2/Inventory/EthernetInterfaces"},
		{"memberships down", "/hsm/v2/memberships"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &flakyHSM{}
			f.discovered.Store(true)
			store := &fakeNodeStore{}
			service := newSyncTestService(t, f, store)
			ctx := context.Background()

			if err := service.SyncNodesFromHSM(ctx); err != nil {
				t.Fatalf("good sync: %v", err)
			}
			before := append(store.nodes[:0:0], store.nodes...)
			if len(before) != 1 {
				t.Fatalf("want 1 node after good sync, got %d", len(before))
			}

			if tc.path == "" {
				f.down.Store(true)
			} else {
				f.downPath.Store(tc.path)
			}
			for i := 0; i < 3; i++ {
				err := service.SyncNodesFromHSM(ctx)
				t.Logf("sync %d during outage: err=%v", i+1, err)
				if err == nil {
					t.Fatalf("sync %d during outage returned nil error", i+1)
				}
			}
			if !reflect.DeepEqual(store.nodes, before) {
				t.Fatalf("store changed during outage:\nbefore %+v\nafter  %+v", before, store.nodes)
			}
		})
	}
}
