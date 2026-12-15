// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package provider_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/luthermonson/go-proxmox"
	"github.com/stretchr/testify/require"

	"github.com/siderolabs/omni-infra-provider-proxmox/internal/pkg/provider"
)

// TestResolveISOStorageIsStable reproduces https://github.com/siderolabs/omni-infra-provider-proxmox/issues/102:
// Proxmox lists storages in no stable order, so the ISO storage must be picked once and then reused by name.
func TestResolveISOStorageIsStable(t *testing.T) {
	var listCalls atomic.Int32

	write := func(w http.ResponseWriter, data any) {
		w.Header().Set("Content-Type", "application/json")
		require.NoError(t, json.NewEncoder(w).Encode(map[string]any{"data": data}))
	}

	mux := http.NewServeMux()
	mux.HandleFunc(fmt.Sprintf("/nodes/%s/status", fakeNode), func(w http.ResponseWriter, _ *http.Request) {
		write(w, map[string]any{})
	})
	mux.HandleFunc(fmt.Sprintf("/nodes/%s/storage", fakeNode), func(w http.ResponseWriter, _ *http.Request) {
		storages := []map[string]any{
			{"storage": "cephfs01", "content": "iso,vztmpl", "enabled": 1},
			{"storage": "local", "content": "iso,backup", "enabled": 1},
		}

		// flip the order on every call
		if listCalls.Add(1)%2 == 0 {
			storages[0], storages[1] = storages[1], storages[0]
		}

		write(w, storages)
	})
	mux.HandleFunc(fmt.Sprintf("/nodes/%s/storage/{name}/status", fakeNode), func(w http.ResponseWriter, r *http.Request) {
		write(w, map[string]any{"content": "iso", "enabled": 1, "active": 1, "type": r.PathValue("name")})
	})

	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	node, err := proxmox.NewClient(srv.URL).Node(t.Context(), fakeNode)
	require.NoError(t, err)

	picked, err := provider.ResolveISOStorage(t.Context(), node, "")
	require.NoError(t, err)
	require.Equal(t, "cephfs01", picked.Name)

	// without pinning, the next pick lands on a different storage
	unpinned, err := provider.ResolveISOStorage(t.Context(), node, "")
	require.NoError(t, err)
	require.Equal(t, "local", unpinned.Name)

	for range 3 {
		pinned, err := provider.ResolveISOStorage(t.Context(), node, picked.Name)
		require.NoError(t, err)
		require.Equal(t, picked.Name, pinned.Name)
		require.Equal(t, fakeNode, pinned.Node)
	}
}

// TestFindISOStorage covers the machines which started the ISO download before the ISO storage was saved in the state:
// the storage that holds the ISO must be found instead of picking any ISO storage.
func TestFindISOStorage(t *testing.T) {
	const isoName = "talos.iso"

	write := func(w http.ResponseWriter, data any) {
		w.Header().Set("Content-Type", "application/json")
		require.NoError(t, json.NewEncoder(w).Encode(map[string]any{"data": data}))
	}

	newNode := func(t *testing.T, holders ...string) *proxmox.Node {
		t.Helper()

		mux := http.NewServeMux()
		mux.HandleFunc(fmt.Sprintf("/nodes/%s/status", fakeNode), func(w http.ResponseWriter, _ *http.Request) {
			write(w, map[string]any{})
		})
		mux.HandleFunc(fmt.Sprintf("/nodes/%s/storage", fakeNode), func(w http.ResponseWriter, _ *http.Request) {
			write(w, []map[string]any{
				{"storage": "disabled", "content": "iso", "enabled": 0},
				{"storage": "local-lvm", "content": "images,rootdir", "enabled": 1},
				{"storage": "cephfs01", "content": "iso,vztmpl", "enabled": 1},
				{"storage": "local", "content": "iso,backup", "enabled": 1},
			})
		})
		mux.HandleFunc(fmt.Sprintf("/nodes/%s/storage/{storage}/content/{volid...}", fakeNode), func(w http.ResponseWriter, r *http.Request) {
			storage := r.PathValue("storage")

			if r.PathValue("volid") != storage+":iso/"+isoName || !slices.Contains(holders, storage) {
				http.Error(w, "volume does not exist", http.StatusInternalServerError)

				return
			}

			write(w, map[string]any{"volid": r.PathValue("volid")})
		})

		srv := httptest.NewServer(mux)
		t.Cleanup(srv.Close)

		node, err := proxmox.NewClient(srv.URL).Node(t.Context(), fakeNode)
		require.NoError(t, err)

		return node
	}

	for _, tt := range []struct {
		name     string
		expected string
		holders  []string
	}{
		{name: "ISO on the second ISO storage", holders: []string{"local"}, expected: "local"},
		{name: "ISO on the first ISO storage", holders: []string{"cephfs01"}, expected: "cephfs01"},
		{name: "ISO only on a disabled storage", holders: []string{"disabled"}},
		{name: "ISO missing"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			storage, err := provider.FindISOStorage(t.Context(), newNode(t, tt.holders...), isoName)
			require.NoError(t, err)
			require.Equal(t, tt.expected, storage)
		})
	}
}
