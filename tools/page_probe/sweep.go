package main

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

const pageBytes = 4096
const defaultMarker = "vHive lazy restore probe"

type fixture struct {
	Source string `json:"source"`
	MD5    string `json:"md5"`
	data   []byte
}

func chunkObject(key string) string {
	return bucket + "/_chunks/" + key[:2] + "/" + key
}

// A hash identifies the fixture bytes. Each sweep measures those bytes under
// a fresh cache key, so its cold and warmed trials control their own residency.
func loadFixtures(list string, fetch func(string) ([]byte, error)) ([]fixture, error) {
	dir := "."
	specs := strings.Split(list, ",")
	if path, ok := strings.CutPrefix(list, "@"); ok {
		b, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		dir = filepath.Dir(path)
		specs = strings.Split(strings.TrimSpace(string(b)), "\n")
	}
	var pages []fixture
	seen := map[string]bool{}
	for _, spec := range specs {
		spec = strings.TrimSpace(spec)
		if spec == "" {
			return nil, errors.New("empty entry in page list")
		}
		var data []byte
		var err error
		key, decodeErr := hex.DecodeString(spec)
		byHash := decodeErr == nil && len(key) == md5.Size
		if byHash {
			data, err = fetch(hex.EncodeToString(key))
		} else {
			path := spec
			if !filepath.IsAbs(path) {
				path = filepath.Join(dir, path)
			}
			f, e := os.Open(path)
			if e != nil {
				return nil, e
			}
			data, err = io.ReadAll(io.LimitReader(f, pageBytes+1))
			f.Close()
		}
		if err != nil {
			return nil, fmt.Errorf("page %q: %w", spec, err)
		}
		if len(data) != pageBytes {
			return nil, fmt.Errorf("page %q: expected 4096 bytes", spec)
		}
		hash := fmt.Sprintf("%x", md5.Sum(data))
		if byHash && !strings.EqualFold(hash, spec) {
			return nil, fmt.Errorf("page %q: content digest is %s", spec, hash)
		}
		if seen[hash] {
			return nil, fmt.Errorf("duplicate page content %s", hash)
		}
		seen[hash] = true
		pages = append(pages, fixture{Source: spec, MD5: hash, data: data})
	}
	return pages, nil
}

// The guest times a fixed, page-aligned mapping. Locate its marker on recipe
// entry boundaries, and give only that slot a private backing object for the sweep.
func sweepRecipe(original []byte, base Function) (recipe []byte, slot int, key string, err error) {
	if len(original) == 0 || len(original)%md5.Size != 0 {
		return nil, 0, "", errors.New("invalid 4 KiB recipe length")
	}
	var marker []byte
	if base.ChunkKey != "" {
		marker, err = hex.DecodeString(base.ChunkKey)
		if err != nil {
			return nil, 0, "", err
		}
	} else {
		content := defaultMarker
		for _, s := range base.Env {
			if v, ok := strings.CutPrefix(s, "PAGE_CONTENT="); ok {
				content = v
			}
		}
		if len(content) == 0 || len(content) > pageBytes {
			return nil, 0, "", errors.New("invalid probe marker content")
		}
		page := bytes.Repeat([]byte(content), pageBytes/len(content)+1)[:pageBytes]
		sum := md5.Sum(page)
		marker = sum[:]
	}
	slot = -1
	for i := 0; i < len(original); i += md5.Size {
		if !bytes.Equal(original[i:i+md5.Size], marker) {
			continue
		}
		if slot >= 0 {
			return nil, 0, "", errors.New("base marker occurs more than once in the recipe")
		}
		slot = i / md5.Size
	}
	if slot < 0 {
		return nil, 0, "", errors.New("base marker missing; set the base probe's chunk_key to its measured marker key")
	}
	var private [md5.Size]byte
	if _, err = rand.Read(private[:]); err != nil {
		return nil, 0, "", err
	}
	recipe = bytes.Clone(original)
	copy(recipe[slot*md5.Size:], private[:])
	return recipe, slot, hex.EncodeToString(private[:]), nil
}

func (h *host) sweep(base Function, list string, trials int, out string) (err error) {
	if err = h.checkSnapshot(base); err != nil {
		return err
	}
	pages, err := loadFixtures(list, func(hash string) ([]byte, error) { return h.mc("cat", chunkObject(hash)) })
	if err != nil {
		return err
	}
	source := bucket + "/" + base.Revision + "/"
	original, err := h.mc("cat", source+"recipe_file")
	if err != nil {
		return err
	}
	recipe, slot, key, err := sweepRecipe(original, base)
	if err != nil {
		return err
	}
	variant := base
	variant.Revision = "cold-sweep-" + key
	variant.ChunkKey = key
	target := bucket + "/" + variant.Revision + "/"
	plan := map[string]any{"base": base, "revision": variant.Revision, "recipe_slot": slot, "fixture_cache_key": key, "trials": trials, "pages": pages}
	if err = writeJSON(filepath.Join(out, "sweep.json"), plan); err != nil {
		return err
	}

	// Only delete objects from this invocation, including after cancellation.
	// Register destinations before writing in case a transfer times out after commit.
	var created []string
	defer func() {
		for _, object := range created {
			_, e := h.mcInput(context.Background(), nil, "rm", "--force", object)
			err = errors.Join(err, e)
		}
	}()
	for _, name := range []string{"snap_file", "info_file"} {
		created = append(created, target+name)
		if _, err = h.mc("cp", "--quiet", source+name, target+name); err != nil {
			return err
		}
	}
	created = append(created, target+"recipe_file", chunkObject(key))
	if _, err = h.mcInput(h.ctx, recipe, "pipe", target+"recipe_file"); err != nil {
		return err
	}
	for _, page := range pages {
		if _, err = h.mcInput(h.ctx, page.data, "pipe", chunkObject(key)); err != nil {
			return err
		}
		variant.Name = page.MD5
		variant.fixtureMD5 = page.MD5
		variant.FirstByte = &page.data[0]
		dir := filepath.Join(out, page.MD5)
		if err = os.Mkdir(dir, 0700); err != nil {
			return err
		}
		if err = h.measureWarmer(dir, variant, [][]Function{{variant}}, trials); err != nil {
			return err
		}
	}
	return nil
}
