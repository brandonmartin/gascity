package main

import (
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
)

// gc ready's open end: the store-less rig is never opened, the healthy rig is,
// and a rig whose store exists but will not open still fails the query, named.
func TestReadyRigLegStoresNeverOpensAStorelessRigAndStillFailsLoud(t *testing.T) {
	prev := readyRigStoreOpener
	t.Cleanup(func() { readyRigStoreOpener = prev })
	for name, cityPath := range storelessRigCityPaths(t) {
		var openedMu sync.Mutex
		opened := map[string]int{}
		readyRigStoreOpener = func(*config.City) rigStoreOpener {
			return func(rigPath, _ string) (beads.Store, error) {
				openedMu.Lock()
				opened[filepath.Base(rigPath)]++
				openedMu.Unlock()
				if strings.Contains(rigPath, "stored-fails") {
					return nil, errors.New("dolt: connection refused")
				}
				return beads.NewMemStore(), nil
			}
		}
		cfg := storelessRigCity(t, "")
		stores, err := readyRigLegStores(cfg, cityPath)
		if err != nil {
			t.Fatalf("%s: readyRigLegStores with a store-less rig = %v, want the healthy rig served", name, err)
		}
		if _, ok := stores["broken"]; ok || stores["healthy"] == nil {
			t.Errorf("%s: rig legs = %v, want healthy only", name, sortedStoreNames(stores))
		}
		openedMu.Lock()
		storelessRigOpens := opened[filepath.Base(cfg.Rigs[0].Path)]
		openedMu.Unlock()
		if storelessRigOpens != 0 {
			t.Errorf("%s: the store-less rig was opened", name)
		}
		failing := filepath.Join(t.TempDir(), "stored-fails")
		writeHostedGuardFile(t, filepath.Join(failing, ".beads", "metadata.json"), `{"database":"dolt","backend":"dolt"}`)
		cfg.Rigs = append(cfg.Rigs, config.Rig{Name: "stored", Path: failing})
		if _, err := readyRigLegStores(cfg, cityPath); err == nil || !strings.Contains(err.Error(), `rig "stored" store:`) {
			t.Errorf("%s: readyRigLegStores with a rig whose store will not open = %v, want the loud failure naming it", name, err)
		}
	}
}
