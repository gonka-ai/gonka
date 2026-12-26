package artifacts

import (
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"
)

const (
	openingStage     = int64(100)
	openingArtifacts = 300
)

func writeStageStore(t *testing.T, baseDir, modelID string) string {
	t.Helper()
	dir := filepath.Join(baseDir, "100", encodeModelID(modelID))
	store, err := OpenSMST(dir)
	if err != nil {
		t.Fatal(err)
	}
	fillStore(t, store, openingArtifacts, 100)
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	return filepath.Join(dir, "artifacts.data")
}

func manageStage(t *testing.T, baseDir string) *ManagedArtifactStore {
	t.Helper()
	m := NewManagedArtifactStore(baseDir, 3)
	t.Cleanup(func() { _ = m.Close() })
	m.ActivateStage(openingStage)
	return m
}

func cutArtifactData(t *testing.T, path string) (complete []byte) {
	t.Helper()
	complete, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(path, int64(len(complete)/3*2)); err != nil {
		t.Fatal(err)
	}
	return complete
}

// Test flow:
// 1. Write one store and reopen its stage with a manager whose open waits until every caller has started.
// 2. Ask for the store at the same time the way ML node batches, the commit worker and proof requests do.
// 3. Expect one open and the same store for every caller.
func TestManagedArtifactStore_ConcurrentCallersShareOneOpen(t *testing.T) {
	dir := t.TempDir()
	writeStageStore(t, dir, "model-a")
	m := manageStage(t, dir)

	const callers = 12
	var opens atomic.Int32
	var started, finished sync.WaitGroup
	started.Add(callers)
	m.openStore = func(dir string) (*SMSTArtifactStore, error) {
		opens.Add(1)
		started.Wait()
		return OpenSMST(dir)
	}

	getters := []func(int64, string) (ArtifactStore, error){m.GetOrCreateStore, m.GetStore, m.GetStoreForServing}
	stores := make([]ArtifactStore, callers)
	errs := make([]error, callers)
	for i := range callers {
		finished.Go(func() {
			started.Done()
			stores[i], errs[i] = getters[i%len(getters)](openingStage, "model-a")
		})
	}
	finished.Wait()

	for i := range callers {
		if errs[i] != nil || stores[i] != stores[0] {
			t.Fatalf("caller %d got store %p, error %v; want %p", i, stores[i], errs[i], stores[0])
		}
	}
	if got := opens.Load(); got != 1 {
		t.Fatalf("store opened %d times, want 1", got)
	}
}

// Test flow:
// 1. Let the first open of a new store fail and ask for that store from twelve callers at the same moment.
// 2. Expect one open and its error for every caller.
// 3. Ask again a moment later and expect the store from a second open.
func TestManagedArtifactStore_WaitingCallersShareFailedOpen(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := manageStage(t, t.TempDir())
		var opens atomic.Int32
		m.openStore = func(dir string) (*SMSTArtifactStore, error) {
			if opens.Add(1) == 1 {
				return nil, syscall.ENOSPC
			}
			return OpenSMST(dir)
		}

		errs := make([]error, 12)
		var callers sync.WaitGroup
		for i := range errs {
			callers.Go(func() { _, errs[i] = m.GetOrCreateStore(openingStage, "model-a") })
		}
		callers.Wait()
		for i, err := range errs {
			if !errors.Is(err, syscall.ENOSPC) {
				t.Fatalf("caller %d got error %v, want the one of the failed open", i, err)
			}
		}
		if got := opens.Load(); got != 1 {
			t.Fatalf("store opened %d times, want 1", got)
		}

		time.Sleep(time.Nanosecond)
		if _, err := m.GetOrCreateStore(openingStage, "model-a"); err != nil {
			t.Fatalf("GetOrCreateStore after the failure: %v, want a second open", err)
		}
	})
}

// Test flow:
// 1. Write two model stores for one stage and cut the data of one below its committed count.
// 2. Ask for the damaged store repeatedly the way ML node batches, the commit worker and proof requests do.
// 3. Expect a refusal every time, the healthy store in every stage list and one open of each store.
func TestManagedArtifactStore_RefusedStoreIsReplayedOnce(t *testing.T) {
	dir := t.TempDir()
	cutArtifactData(t, writeStageStore(t, dir, "damaged"))
	writeStageStore(t, dir, "healthy")
	m := manageStage(t, dir)

	opens := map[string]int{}
	m.openStore = func(dir string) (*SMSTArtifactStore, error) {
		opens[filepath.Base(dir)]++
		return OpenSMST(dir)
	}

	for range 3 {
		if _, err := m.GetOrCreateStore(openingStage, "damaged"); !errors.Is(err, errStoreRefused) {
			t.Fatalf("GetOrCreateStore: %v, want a refusal", err)
		}
		if _, err := m.GetStoreForServing(openingStage, "damaged"); !errors.Is(err, errStoreRefused) {
			t.Fatalf("GetStoreForServing: %v, want a refusal", err)
		}
		for name, list := range map[string]func(int64) ([]StageModelStore, error){"stage": m.GetStoresForStage, "serving": m.GetStoresForServing} {
			stores, err := list(openingStage)
			if err != nil || len(stores) != 1 || stores[0].ModelID != "healthy" {
				t.Fatalf("%s list: %v, %v; want only the healthy store", name, stores, err)
			}
		}
	}
	if opens["damaged"] != 1 || opens["healthy"] != 1 {
		t.Fatalf("opens per store: %v, want one each", opens)
	}
}

// Test flow:
// 1. Cut the data of a store, get the refusal and put the complete data back.
// 2. Expect the same refusal until the retry interval ends and from the call that starts the retry.
// 3. Let the retry finish and expect the store with every artifact.
func TestManagedArtifactStore_RestoredStoreOpensAfterRetryInterval(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		path := writeStageStore(t, dir, "model-a")
		complete := cutArtifactData(t, path)
		m := manageStage(t, dir)

		expectRefusal := func(call string) {
			t.Helper()
			if _, err := m.GetStore(openingStage, "model-a"); !errors.Is(err, errStoreRefused) {
				t.Fatalf("GetStore %s: %v, want a refusal", call, err)
			}
			synctest.Wait()
		}

		expectRefusal("on cut data")
		if err := os.WriteFile(path, complete, 0644); err != nil {
			t.Fatal(err)
		}
		time.Sleep(refusedStoreRetryInterval - time.Nanosecond)
		expectRefusal("before the retry interval ends")
		time.Sleep(time.Nanosecond)
		expectRefusal("that starts the retry")
		store, err := m.GetStore(openingStage, "model-a")
		if err != nil {
			t.Fatalf("GetStore after the retry: %v", err)
		}
		if count := store.Count(); count != openingArtifacts {
			t.Fatalf("restored store has %d artifacts, want %d", count, openingArtifacts)
		}
	})
}

// Test flow:
// 1. Damage one of two stores of a stage and make every replay of it take ten seconds.
// 2. After the retry interval ask for the stage and for the damaged store in every way, three times.
// 3. Expect every answer without waiting, the healthy store in every list and a single retry.
func TestManagedArtifactStore_RefusedStoreRetryDoesNotBlockCallers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		cutArtifactData(t, writeStageStore(t, dir, "damaged"))
		writeStageStore(t, dir, "healthy")
		m := manageStage(t, dir)

		const replayTime = 10 * time.Second
		var replays atomic.Int32
		m.openStore = func(dir string) (*SMSTArtifactStore, error) {
			if filepath.Base(dir) == "damaged" {
				replays.Add(1)
				time.Sleep(replayTime)
			}
			return OpenSMST(dir)
		}
		if _, err := m.GetStoresForStage(openingStage); err != nil {
			t.Fatal(err)
		}
		time.Sleep(refusedStoreRetryInterval)

		asked := time.Now()
		for range 3 {
			for name, list := range map[string]func(int64) ([]StageModelStore, error){"stage": m.GetStoresForStage, "serving": m.GetStoresForServing} {
				stores, err := list(openingStage)
				if err != nil || len(stores) != 1 || stores[0].ModelID != "healthy" {
					t.Fatalf("%s list: %v, %v; want only the healthy store", name, stores, err)
				}
			}
			for name, get := range map[string]func(int64, string) (ArtifactStore, error){"GetOrCreateStore": m.GetOrCreateStore, "GetStoreForServing": m.GetStoreForServing} {
				if _, err := get(openingStage, "damaged"); !errors.Is(err, errStoreRefused) {
					t.Fatalf("%s: %v, want a refusal", name, err)
				}
			}
		}
		if waited := time.Since(asked); waited != 0 {
			t.Fatalf("callers waited %v for the retry, want no wait", waited)
		}
		time.Sleep(replayTime)
		synctest.Wait()
		if got := replays.Load(); got != 2 {
			t.Fatalf("damaged store replayed %d times, want the first open and one retry", got)
		}
	})
}

// Test flow:
// 1. Get the refusal of a damaged store, restore its data and start the retry.
// 2. Prune the stage, switch it or close the manager once the retry has opened the store.
// 3. Expect that store closed and none left in the manager.
func TestManagedArtifactStore_LateRetryLeavesNoStore(t *testing.T) {
	for name, interrupt := range map[string]func(*ManagedArtifactStore) error{
		"stage pruned":   func(m *ManagedArtifactStore) error { return m.PruneStore(openingStage) },
		"stage switched": func(m *ManagedArtifactStore) error { m.ActivateStage(openingStage + 1); return nil },
		"manager closed": func(m *ManagedArtifactStore) error { return m.Close() },
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				dir := t.TempDir()
				path := writeStageStore(t, dir, "model-a")
				complete := cutArtifactData(t, path)
				m := manageStage(t, dir)
				if _, err := m.GetStore(openingStage, "model-a"); !errors.Is(err, errStoreRefused) {
					t.Fatalf("GetStore: %v, want a refusal", err)
				}
				if err := os.WriteFile(path, complete, 0644); err != nil {
					t.Fatal(err)
				}
				time.Sleep(refusedStoreRetryInterval)

				var retried *SMSTArtifactStore
				var interruptErr error
				m.openStore = func(dir string) (*SMSTArtifactStore, error) {
					var err error
					retried, err = OpenSMST(dir)
					interruptErr = interrupt(m)
					return retried, err
				}
				_, _ = m.GetStore(openingStage, "model-a")
				synctest.Wait()

				if retried == nil || interruptErr != nil {
					t.Fatalf("retry opened %v, interruption failed with %v", retried, interruptErr)
				}
				if left := len(m.stores) + len(m.serving); left != 0 {
					t.Fatalf("manager holds %d stores, want none", left)
				}
				if err := retried.Flush(); !errors.Is(err, ErrStoreClosed) {
					t.Fatalf("Flush of the retried store: %v, want ErrStoreClosed", err)
				}
			})
		})
	}
}

// Test flow:
// 1. Open a store for a proof request and activate its stage during that open or after it.
// 2. Expect one open and the same store for ML node batches, the stage list and proof requests.
// 3. Add an artifact to it, deactivate the stage and expect the store closed.
func TestManagedArtifactStore_ActivationKeepsServingStore(t *testing.T) {
	for name, activatesDuringOpen := range map[string]bool{"during the open": true, "after the open": false} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			writeStageStore(t, dir, "model-a")
			m := NewManagedArtifactStore(dir, 3)
			t.Cleanup(func() { _ = m.Close() })

			opens := 0
			m.openStore = func(dir string) (*SMSTArtifactStore, error) {
				opens++
				if activatesDuringOpen {
					m.ActivateStage(openingStage)
				}
				return OpenSMST(dir)
			}
			served, err := m.GetStoreForServing(openingStage, "model-a")
			if err != nil {
				t.Fatal(err)
			}
			m.ActivateStage(openingStage)

			stores, err := m.GetStoresForStage(openingStage)
			if err != nil || len(stores) != 1 {
				t.Fatalf("stage list: %v, %v; want one store", stores, err)
			}
			if opens != 1 {
				t.Fatalf("store opened %d times, want 1", opens)
			}
			for getter, get := range map[string]func(int64, string) (ArtifactStore, error){"GetOrCreateStore": m.GetOrCreateStore, "GetStoreForServing": m.GetStoreForServing} {
				if store, err := get(openingStage, "model-a"); err != nil || store != served || store != stores[0].Store {
					t.Fatalf("%s: store %p, error %v; want %p", getter, store, err, served)
				}
			}
			if err := served.AddWithNode(openingArtifacts, pagedTestVector(openingArtifacts), "n"); err != nil {
				t.Fatalf("AddWithNode on the active stage: %v", err)
			}
			m.DeactivateStage()
			if err := served.Flush(); !errors.Is(err, ErrStoreClosed) {
				t.Fatalf("Flush after deactivation: %v, want ErrStoreClosed", err)
			}
		})
	}
}

// Test flow:
// 1. Switch the active stage while the first caller replays a store of the old stage.
// 2. Expect the stage error for it and for the caller that was next in line.
// 3. Expect no second replay.
func TestManagedArtifactStore_StageSwitchStopsWaitingCallers(t *testing.T) {
	dir := t.TempDir()
	writeStageStore(t, dir, "model-a")
	m := manageStage(t, dir)

	opens := 0
	m.openStore = func(dir string) (*SMSTArtifactStore, error) {
		opens++
		m.ActivateStage(openingStage + 1)
		return OpenSMST(dir)
	}

	key := storeKey{stage: openingStage, modelID: "model-a"}
	for caller := range 2 {
		if store, err := m.openOnce(key, false); store != nil || !errors.Is(err, ErrStageNotActive) {
			t.Fatalf("caller %d got store %v, error %v; want ErrStageNotActive", caller, store, err)
		}
	}
	if opens != 1 {
		t.Fatalf("store opened %d times, want 1", opens)
	}
}
