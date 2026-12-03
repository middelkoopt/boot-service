// SPDX-FileCopyrightText: © 2026 OpenCHAMI a Series of LF Projects, LLC
//
// SPDX-License-Identifier: MIT

package hsm

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	v1 "github.com/openchami/boot-service/apis/boot.openchami.io/v1"
)

// fakeSMD serves a small SMD inventory: a compute node with two interfaces
// (the second its boot MAC, as the sync takes the last), its BMC with one,
// and their group membership. With
// discovered unset it is empty, as before `ochami discover`. It filters
// EthernetInterfaces by MACAddress and ComponentID like SMD, unless
// ignoreFilter is set, as an SMD that does not know the key would.
type fakeSMD struct {
	mu           sync.Mutex
	discovered   bool
	ignoreFilter bool
	requests     atomic.Int32
}

func (f *fakeSMD) discover() {
	f.mu.Lock()
	f.discovered = true
	f.mu.Unlock()
}

func (f *fakeSMD) inventory() ([]HSMComponent, []HSMEthernetInterface, []HSMMembership) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.discovered {
		return []HSMComponent{}, []HSMEthernetInterface{}, []HSMMembership{}
	}
	return []HSMComponent{
		{ID: "x1000c0s0b0", Type: "NodeBMC"},
		{ID: "x1000c0s0b0n0", Type: "Node", Role: "Compute", SubRole: "Worker", NID: 1},
	}, []HSMEthernetInterface{
		{MACAddress: "02:00:00:00:00:01", ComponentID: "x1000c0s0b0", Type: "NodeBMC"},
		{MACAddress: "52:54:00:00:00:02", ComponentID: "x1000c0s0b0n0", Type: "Node", IPAddress: "10.5.2.1"},
		{MACAddress: "52:54:00:00:00:01", ComponentID: "x1000c0s0b0n0", Type: "Node", IPAddress: "10.5.1.1"},
	}, []HSMMembership{
		{ID: "x1000c0s0b0", GroupLabels: []string{}},
		{ID: "x1000c0s0b0n0", GroupLabels: []string{"compute", "slurm"}},
	}
}

func (f *fakeSMD) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.requests.Add(1)
	components, interfaces, memberships := f.inventory()
	w.Header().Set("Content-Type", "application/json")
	encode := func(v interface{}) { _ = json.NewEncoder(w).Encode(v) }
	path := r.URL.Path
	switch {
	case path == "/hsm/v2/State/Components":
		encode(HSMResponse{Components: components})
	case strings.HasPrefix(path, "/hsm/v2/State/Components/ByNID/"):
		nid := strings.TrimPrefix(path, "/hsm/v2/State/Components/ByNID/")
		for _, c := range components {
			if c.Type == "Node" && strconv.Itoa(int(c.NID)) == nid {
				encode(c)
				return
			}
		}
		http.NotFound(w, r)
	case strings.HasPrefix(path, "/hsm/v2/State/Components/"):
		id := strings.TrimPrefix(path, "/hsm/v2/State/Components/")
		for _, c := range components {
			if c.ID == id {
				encode(c)
				return
			}
		}
		http.NotFound(w, r)
	case path == "/hsm/v2/Inventory/EthernetInterfaces":
		mac, comp := r.URL.Query().Get("MACAddress"), r.URL.Query().Get("ComponentID")
		matched := []HSMEthernetInterface{}
		for _, iface := range interfaces {
			if f.ignoreFilter ||
				((mac == "" || strings.EqualFold(iface.MACAddress, mac)) && (comp == "" || iface.ComponentID == comp)) {
				matched = append(matched, iface)
			}
		}
		encode(matched)
	case path == "/hsm/v2/memberships":
		encode(memberships)
	case strings.HasPrefix(path, "/hsm/v2/memberships/"):
		id := strings.TrimPrefix(path, "/hsm/v2/memberships/")
		for _, m := range memberships {
			if m.ID == id {
				encode(m)
				return
			}
		}
		http.NotFound(w, r)
	default:
		http.NotFound(w, r)
	}
}

// TestResolveNodeByIdentifier_MatchesSync checks that a node added to SMD
// after a sync resolves by xname, NID and MAC, past the client cache that
// sync filled, to the same node the next sync stores, and that the lookup
// itself stores nothing.
func TestResolveNodeByIdentifier_MatchesSync(t *testing.T) {
	for _, ignoreFilter := range []bool{false, true} {
		t.Run("ignoreFilter="+strconv.FormatBool(ignoreFilter), func(t *testing.T) {
			smd := &fakeSMD{ignoreFilter: ignoreFilter}
			store := &fakeNodeStore{}
			service := newSyncTestService(t, smd, store)
			ctx := context.Background()

			if err := service.SyncNodesFromHSM(ctx); err != nil { // caches the empty inventory
				t.Fatalf("first sync: %v", err)
			}
			smd.discover()

			ids := []string{"x1000c0s0b0n0", "1", "52:54:00:00:00:01", "52:54:00:00:00:01"}
			specs := make([]v1.NodeSpec, 0, len(ids))
			for _, id := range ids {
				node, err := service.ResolveNodeByIdentifier(ctx, id)
				if err != nil {
					t.Fatalf("ResolveNodeByIdentifier(%s): %v", id, err)
				}
				specs = append(specs, node.Spec)
			}
			if store.count() != 0 {
				t.Fatalf("the lookup stored %d nodes", store.count())
			}

			if err := service.SyncNodesFromHSM(ctx); err != nil {
				t.Fatalf("second sync: %v", err)
			}
			if store.count() != 1 {
				t.Fatalf("expected the sync to store one node, got %d", store.count())
			}
			want := store.nodes[0].Spec
			for i, spec := range specs {
				if !reflect.DeepEqual(spec, want) {
					t.Fatalf("ResolveNodeByIdentifier(%s) = %+v, the sync stores %+v", ids[i], spec, want)
				}
			}
		})
	}
}

// TestResolveNodeByIdentifier_NotFound checks that what the sync would not
// store for an identifier is not resolved: an unknown MAC, a BMC's xname and
// MAC, a node MAC that is not its boot MAC, an unknown NID, an identifier of
// no known form, and anything before discovery.
func TestResolveNodeByIdentifier_NotFound(t *testing.T) {
	for _, ignoreFilter := range []bool{false, true} {
		t.Run("ignoreFilter="+strconv.FormatBool(ignoreFilter), func(t *testing.T) {
			smd := &fakeSMD{ignoreFilter: ignoreFilter}
			service := newSyncTestService(t, smd, &fakeNodeStore{})
			ctx := context.Background()

			if _, err := service.ResolveNodeByIdentifier(ctx, "x1000c0s0b0n0"); !errors.Is(err, ErrNotFound) {
				t.Fatalf("before discovery: got %v, want ErrNotFound", err)
			}
			smd.discover()
			for _, id := range []string{"52:54:00:00:00:99", "x1000c0s0b0", "02:00:00:00:00:01", "52:54:00:00:00:02", "7", "not-a-node"} {
				if _, err := service.ResolveNodeByIdentifier(ctx, id); !errors.Is(err, ErrNotFound) {
					t.Fatalf("ResolveNodeByIdentifier(%s): got %v, want ErrNotFound", id, err)
				}
			}
		})
	}
}
