package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func TestMinioStoreSelection(t *testing.T) {
	for _, tc := range []struct {
		command, override, saved, endpoint, want string
		wantErr                                  bool
	}{
		{"prepare", "", "", "", "results/store", false},
		{"run", "", "local-store", "", "local-store", false},
		{"sweep", "legacy", "", "", "legacy", false},
		{"prepare", "", "", "external:9000", "", false},
		{"run", "", "local-store", "external:9000", "", false},
		{"run", "explicit", "local-store", "external:9000", "explicit", false},
		{"run", "", "", "", "", true},
	} {
		dir, err := minioStoreDir(tc.command, "results", tc.override, tc.saved, tc.endpoint)
		if dir != tc.want || (err != nil) != tc.wantErr {
			t.Errorf("%+v: got %q, %v", tc, dir, err)
		}
	}
}

func TestMinioStartFailureReleasesLock(t *testing.T) {
	// A startup failure must leave the persistent directory available for retry.
	t.Setenv("MINIO_BIN", filepath.Join(t.TempDir(), "missing-minio"))
	dir := filepath.Join(t.TempDir(), "store")
	h := host{ctx: context.Background()}
	if _, e := h.startMinIO(dir, t.TempDir(), true); e == nil {
		t.Fatal("missing binary accepted")
	}
	f, e := os.Open(dir)
	if e != nil {
		t.Fatal(e)
	}
	defer f.Close()
	if e = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); e != nil {
		t.Fatal(e)
	}
	if _, e = h.startMinIO(dir, t.TempDir(), true); !errors.Is(e, syscall.EWOULDBLOCK) {
		t.Fatalf("second owner: %v", e)
	}
}
