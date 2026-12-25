package pluginapp

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// What a long check has read is saved before the check ends, as Silo may stop
// the plugin meanwhile.
func TestCheckedThemesAreSavedDuringTheCheck(t *testing.T) {
	ctx := context.Background()
	silo := newFakeSilo(t, "movies")
	silo.addMovie("movie:1", "First")
	silo.addMovie("movie:2", "Second")
	s, cfg := newTestServer(t, silo, &fakeProvider{staged: stagedAudio(t)}, nil)
	if err := s.ConfigureLocal(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	if r := s.Execute(ctx, "sync", nil); r.Downloaded != 2 {
		t.Fatalf("%+v", r)
	}
	records := s.general.engine.Records()
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	// A stamp that does not match the first theme's file. The check drops it,
	// so it is gone from the file once the check has saved.
	first := records[0]
	sum := sha256.Sum256([]byte(first.LibraryID + "\x00" + first.LocalPath + "\x00" + first.Filename + "\x00" + first.Checksum + "\x00" + fmt.Sprint(first.Size)))
	key := hex.EncodeToString(sum[:16])
	file := filepath.Join(cfg.StateDir, "stamps.json")
	if err := os.WriteFile(file, []byte(`{"version":1,"stamps":{"`+key+`":{"inode":1,"mtime":1,"ctime":1,"read":1}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	saved := func() bool {
		data, err := os.ReadFile(file)
		return err == nil && !strings.Contains(string(data), key)
	}

	every := stampSaveEvery
	stampSaveEvery = 0
	t.Cleanup(func() { stampSaveEvery = every })
	s, _ = newTestServer(t, silo, &fakeProvider{staged: stagedAudio(t)}, nil)
	if err := s.ConfigureLocal(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	// The check waits for this lock at the second theme.
	lock, err := os.OpenFile(filepath.Join(records[1].LocalPath, ".silo-theme-download.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.Execute(ctx, "sync", nil)
	}()
	defer func() { <-done }()
	defer syscall.Flock(int(lock.Fd()), syscall.LOCK_UN)
	eventually(t, "nothing was saved during the check", saved)
	select {
	case <-done:
		t.Fatal("the check did not wait for the second theme")
	default:
	}
}
