package main

import (
	"bytes"
	"crypto/md5"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func TestSweepRecipeChangesOnlyMeasuredSlot(t *testing.T) {
	marker := md5.Sum(bytes.Repeat([]byte(defaultMarker), pageBytes/len(defaultMarker)+1)[:pageBytes])
	other := bytes.Repeat([]byte{0x12}, md5.Size)
	original := bytes.Join([][]byte{other, marker[:], other}, nil)
	before := bytes.Clone(original)
	recipe, slot, key, e := sweepRecipe(original, Function{})
	if e != nil {
		t.Fatal(e)
	}
	if slot != 1 || !bytes.Equal(before, original) || !bytes.Equal(recipe[:16], other) || !bytes.Equal(recipe[32:], other) || fmt.Sprintf("%x", recipe[16:32]) != key || bytes.Equal(recipe, original) {
		t.Fatal("expected a single changed slot in a separate recipe")
	}
	for _, bad := range [][]byte{other, original[1:], bytes.Repeat(marker[:], 2)} {
		if _, _, _, e = sweepRecipe(bad, Function{}); e == nil {
			t.Fatal("accepted malformed or ambiguous template")
		}
	}
}

func TestSweepLoadsContentAndChecksHashes(t *testing.T) {
	dir := t.TempDir()
	filePage := bytes.Repeat([]byte{42}, pageBytes)
	stored := bytes.Repeat([]byte{17}, pageBytes)
	hash := fmt.Sprintf("%x", md5.Sum(stored))
	if e := os.WriteFile(filepath.Join(dir, "p.bin"), filePage, 0600); e != nil {
		t.Fatal(e)
	}
	list := filepath.Join(dir, "list")
	if e := os.WriteFile(list, []byte("p.bin\n"+hash+"\n"), 0600); e != nil {
		t.Fatal(e)
	}
	pages, e := loadFixtures("@"+list, func(key string) ([]byte, error) {
		if key != hash {
			t.Fatal(key)
		}
		return stored, nil
	})
	if e != nil {
		t.Fatal(e)
	}
	if len(pages) != 2 || !bytes.Equal(pages[0].data, filePage) || pages[1].MD5 != hash {
		t.Fatal("list order or contents changed")
	}
	for _, bad := range [][]byte{stored[:1024], filePage} {
		if _, e = loadFixtures(hash, func(string) ([]byte, error) { return bad, nil }); e == nil {
			t.Fatal("accepted incorrect backing object")
		}
	}
}

func TestSweepCountersRequireControlledCacheState(t *testing.T) {
	path := filepath.Join(t.TempDir(), "counters.csv")
	if err := os.WriteFile(path, []byte("ChunkHash,Hits,Calls\nkey,1,3\n"), 0600); err != nil {
		t.Fatal(err)
	}
	resident := true
	rows := []sample{{Condition: "warm", ContentMD5: "fixture", ChunkKey: "key", Cached: &resident}}
	if err := attachCounters(path, rows); err != nil {
		t.Fatal(err)
	}
	rows[0].Condition = "cold"
	if err := attachCounters(path, rows); err == nil {
		t.Fatal("accepted a hit in a cold trial")
	}
}

func TestSweepConditions(t *testing.T) {
	variant := Function{Name: "fixture"}
	conditions := sweepConditions([]Function{{Name: "a"}, {Name: "b"}}, variant)
	if len(conditions) != 3 || conditions[0].label != "cold" {
		t.Fatal(conditions)
	}
	for i, name := range []string{"a", "b"} {
		condition := conditions[i+1]
		if condition.label != "warm-"+name || condition.warmer.Name != name {
			t.Fatal(condition)
		}
	}
	defaults := sweepConditions(nil, variant)
	if len(defaults) != 2 || defaults[0].label != "warm" || defaults[0].warmer.Name != variant.Name || defaults[1].label != "cold" {
		t.Fatal(defaults)
	}
}
