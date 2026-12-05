package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestSummaryUsesGuestClockAndPoolsRepeatReads(t *testing.T) {
	path := filepath.Join(t.TempDir(), "samples.jsonl")
	rows := []byte(`{"region":"one","condition":"cold","trial":1,"client_elapsed_ns":1000,"latency_ns":[20,2,4],"cached_before_probe":false}
{"region":"one","condition":"cold","trial":2,"client_elapsed_ns":2000,"latency_ns":[10,1,8],"cached_before_probe":true}
{"region":"two","condition":"cold","trial":1,"client_elapsed_ns":500}
`)
	if err := os.WriteFile(path, rows, 0600); err != nil {
		t.Fatal(err)
	}
	var output bytes.Buffer
	if err := summarizeFile(path, &output); err != nil {
		t.Fatal(err)
	}
	var got map[string]map[string]map[string]float64
	if err := json.Unmarshal(output.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	s := got["one"]["cold"]
	if s["first_median_ns"] != 15 || s["repeat_median_ns"] != 3 || s["verified_hits"] != 1 || got["two"]["cold"]["client_median_ns"] != 500 {
		t.Fatal(output.String())
	}
}

func TestSavedCatalogReusesRelativeProtoAndRequest(t *testing.T) {
	dir := t.TempDir()
	for name, body := range map[string]string{
		"api.proto":    "",
		"request.json": `{"payload":2}`,
		"suite.json":   `{"functions":[{"name":"demo","image":"ordinary:1","stargz":"guest:2","proto":"api.proto","method":"svc/Call","request_file":"request.json"}]}`,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	input, err := filepath.Rel(cwd, filepath.Join(dir, "suite.json"))
	if err != nil {
		t.Fatal(err)
	}
	c, err := loadCatalog(input)
	if err != nil {
		t.Fatal(err)
	}
	saved := filepath.Join(t.TempDir(), "catalog.json")
	if err = writeJSON(saved, c); err != nil {
		t.Fatal(err)
	}
	restored, err := loadCatalog(saved)
	if err != nil {
		t.Fatal(err)
	}
	f := restored.Functions[0]
	if f.Proto != filepath.Join(dir, "api.proto") || f.Revision != "cold-demo-0" || f.RequestFile != "" || f.Image != "ordinary:1" || f.Stargz != "guest:2" {
		t.Fatal(f)
	}
}

func TestOutputDirTrailingSlash(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "nested", "results")
	if err := createOutputDir(dir + "/"); err != nil {
		t.Fatal(err)
	}
	if err := createOutputDir(dir); !errors.Is(err, os.ErrExist) {
		t.Fatalf("second run should reject an existing output directory, got %v", err)
	}
}
