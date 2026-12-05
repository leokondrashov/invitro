package main

import (
	"bytes"
	"testing"
)

func TestWorkingSetHashes(t *testing.T) {
	recipe := append(bytes.Repeat([]byte{0xab}, 16), bytes.Repeat([]byte{0x01}, 16)...)
	hashes, err := workingSetHashes([]byte("pfn\n1\n18446744073709551615\n0\n1\n"), recipe)
	const want = "hash\n01010101010101010101010101010101\nabababababababababababababababab\n01010101010101010101010101010101\n"
	if err != nil || string(hashes) != want {
		t.Fatalf("got %q, %v", hashes, err)
	}
	if _, err := workingSetHashes([]byte("pfn\n2\n"), recipe); err == nil {
		t.Fatal("accepted PFN past end of recipe")
	}
	if _, err := workingSetHashes([]byte("pfn\n0\n"), recipe[:31]); err == nil {
		t.Fatal("accepted truncated recipe")
	}
}
