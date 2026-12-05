package main

import (
	"bufio"
	"bytes"
	"encoding/csv"
	"encoding/gob"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

type guestSample struct {
	PageSize int     `json:"page_size_bytes,omitempty"`
	Latency  []int64 `json:"latency_ns,omitempty"`
	Values   []int   `json:"values,omitempty"`
}

type sample struct {
	guestSample
	Region     string `json:"region"`
	ContentMD5 string `json:"content_md5,omitempty"`
	Condition  string `json:"condition"`
	Trial      int    `json:"trial"`
	ClientNS   int64  `json:"client_elapsed_ns"`
	ChunkKey   string `json:"chunk_key,omitempty"`
	Cached     *bool  `json:"cached_before_probe,omitempty"`
	RelayHits  int    `json:"relay_hits"`
	RelayCalls int    `json:"relay_calls"`
}

func decodeGuest(b []byte, f Function) (guestSample, error) {
	var s guestSample
	var fields map[string]json.RawMessage
	if e := json.Unmarshal(b, &fields); e != nil {
		return s, e
	}
	raw := fields[f.TimingField]
	if len(raw) > 0 && raw[0] == '"' {
		var inner string
		if e := json.Unmarshal(raw, &inner); e != nil {
			return s, e
		}
		raw = []byte(inner)
	}
	if e := json.Unmarshal(raw, &s); e != nil {
		return s, e
	}
	if s.PageSize != 4096 || len(s.Latency) < 2 || len(s.Values) != len(s.Latency) {
		return s, fmt.Errorf("%s: invalid guest measurements", f.Name)
	}
	for i, v := range s.Values {
		if s.Latency[i] < 0 || v < 0 || v > 255 || v != s.Values[0] || (f.FirstByte != nil && v != int(*f.FirstByte)) {
			return s, fmt.Errorf("%s: unexpected guest value or duration", f.Name)
		}
	}
	return s, nil
}

func attachCounters(path string, samples []sample) error {
	f, e := os.Open(path)
	if e != nil {
		return e
	}
	defer f.Close()
	r := csv.NewReader(f)
	cols, e := r.Read()
	if e != nil {
		return e
	}
	ki, hi, ci := slices.Index(cols, "ChunkHash"), slices.Index(cols, "Hits"), slices.Index(cols, "Calls")
	if min(ki, hi, ci) < 0 {
		return errors.New("invalid relay counter header")
	}
	type counts struct{ hits, calls int }
	totals := counts{}
	keys := map[string]counts{}
	for {
		row, e := r.Read()
		if e == io.EOF {
			break
		}
		if e != nil {
			return e
		}
		h, e := strconv.Atoi(row[hi])
		if e != nil {
			return e
		}
		c, e := strconv.Atoi(row[ci])
		if e != nil {
			return e
		}
		if c < h || h < 0 {
			return errors.New("invalid relay counter")
		}
		totals.hits += h
		totals.calls += c
		keys[row[ki]] = counts{h, c}
	}
	for i, s := range samples {
		c := totals
		if s.ChunkKey != "" {
			var ok bool
			c, ok = keys[s.ChunkKey]
			if !ok || c.calls == 0 {
				return fmt.Errorf("no relay counter for %s", s.Region)
			}
		}
		if s.ContentMD5 != "" && s.Condition == "cold" && (s.Cached == nil || *s.Cached) {
			return fmt.Errorf("%s: fixture resident before cold probe", s.Region)
		}
		if s.Cached != nil && *s.Cached && c.hits == 0 {
			return fmt.Errorf("%s: resident benchmark key had no relay hits", s.Region)
		}
		if s.ContentMD5 != "" && (s.Condition == "warm" || s.Condition == "cold" && s.ChunkKey != s.ContentMD5) {
			warm := s.Condition == "warm"
			expectedHits := 0
			if warm {
				expectedHits = 1
			}
			if s.Cached == nil || *s.Cached != warm || c.hits != expectedHits || c.calls < 1+expectedHits || c.calls > 2+expectedHits {
				return fmt.Errorf("fixture %s: unexpected %s cache counters (%d hits, %d calls)", s.ContentMD5, s.Condition, c.hits, c.calls)
			}
		}
		samples[i].RelayHits = c.hits
		samples[i].RelayCalls = c.calls
	}
	return nil
}

func (h *host) batch(dir string, w Function, ps []Function, trial int, cond string) ([]sample, error) {
	warm := cond != "cold"
	var samples []sample
	flags := strings.Fields("-chunking -chunkSize 4096 -lazy -upf -cacheSize 1000000 -j 16 -security none")
	e := h.phase(dir, flags, true, func(remote string) error {
		if warm {
			if _, _, e := h.invoke(w, dir, "warm"); e != nil {
				return e
			}
		}
		for _, p := range ps {
			s := sample{Region: p.Name, Condition: cond, Trial: trial, ChunkKey: p.ChunkKey, ContentMD5: p.fixtureMD5}
			if p.ChunkKey != "" {
				b, e := h.ssh(h.ctx, nil, "sh", "-c", `if test -f "$1"; then echo hit; else echo miss; fi`, "_", remote+"/snapshots/_chunks/"+p.ChunkKey[:2]+"/"+p.ChunkKey)
				if e != nil {
					return e
				}
				hit := strings.TrimSpace(string(b)) == "hit"
				s.Cached = &hit
			}
			b, elapsed, e := h.invoke(p, dir, "probe")
			if e != nil {
				return e
			}
			s.ClientNS = elapsed
			if p.TimingField != "" {
				s.guestSample, e = decodeGuest(b, p)
				if e != nil {
					return e
				}
			}
			samples = append(samples, s)
		}
		return nil
	})
	if e != nil {
		return nil, e
	}
	log, e := os.ReadFile(filepath.Join(dir, "relay.log"))
	if e != nil {
		return nil, e
	}
	expected := map[string]bool{}
	for _, p := range ps {
		expected[p.Revision] = true
	}
	if warm {
		expected[w.Revision] = true
	}
	n := len(ps)
	if warm {
		n++
	}
	for rev := range expected {
		if !bytes.Contains(log, []byte("Using remote snapshot for rev "+rev+"\"")) {
			return nil, fmt.Errorf("%s: missing restore of %s", dir, rev)
		}
	}
	if bytes.Count(log, []byte("created VM with ID ")) != n || bytes.Count(log, []byte("Pre-inserting working set of 0 pages")) != n {
		return nil, fmt.Errorf("%s: expected %d lazy restores without prefetch", dir, n)
	}
	return samples, attachCounters(filepath.Join(dir, "hit_rates.csv"), samples)
}

func (h *host) checkSnapshot(f Function) error {
	prefix := bucket + "/" + f.Revision + "/"
	for _, key := range []string{"snap_file", "recipe_file"} {
		if _, err := h.mc("stat", prefix+key); err != nil {
			return err
		}
	}
	data, err := h.mc("cat", prefix+"info_file")
	if err != nil {
		return err
	}
	var info struct{ Image string }
	if err = gob.NewDecoder(bytes.NewReader(data)).Decode(&info); err != nil {
		return fmt.Errorf("%s: invalid snapshot metadata: %w", f.Name, err)
	}
	if info.Image != f.Stargz {
		return fmt.Errorf("%s: prepared guest is %q, requested %q", f.Name, info.Image, f.Stargz)
	}
	return nil
}

func (h *host) measure(ws, ps []Function, trials int, groupProbes bool, out string) error {
	checked := map[string]bool{}
	for _, f := range append(slices.Clone(ws), ps...) {
		if !checked[f.Revision] {
			if err := h.checkSnapshot(f); err != nil {
				return err
			}
			checked[f.Revision] = true
		}
	}
	batches := [][]Function{ps}
	if !groupProbes {
		batches = nil
		for _, probe := range ps {
			batches = append(batches, []Function{probe})
		}
	}
	for _, w := range ws {
		dir := filepath.Join(out, w.Name)
		if err := os.Mkdir(dir, 0700); err != nil {
			return err
		}
		if err := h.measureWarmer(dir, w, batches, trials); err != nil {
			return err
		}
	}
	return nil
}

func (h *host) measureWarmer(dir string, w Function, batches [][]Function, trials int) (err error) {
	return h.measureConditions(dir, batches, trials, []measurementCondition{{"warm", w}, {label: "cold"}})
}

type measurementCondition struct {
	label  string
	warmer Function
}

func (h *host) measureConditions(dir string, batches [][]Function, trials int, conditions []measurementCondition) (err error) {
	path := filepath.Join(dir, "samples.jsonl")
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, file.Close()) }()
	enc := json.NewEncoder(file)
	for trial := 1; trial <= trials; trial++ {
		for _, probes := range batches {
			for i := range conditions {
				condition := conditions[(i+trial-1)%len(conditions)]
				label := condition.label
				phase := fmt.Sprintf("%02d-%s", trial, label)
				if len(batches) > 1 {
					phase += "-" + probes[0].Name
				}
				rows, err := h.batch(filepath.Join(dir, phase), condition.warmer, probes, trial, label)
				if err != nil {
					return err
				}
				for _, s := range rows {
					if err := enc.Encode(s); err != nil {
						return err
					}
				}
			}
		}
	}
	if err := file.Sync(); err != nil {
		return err
	}
	var summary bytes.Buffer
	if err := summarizeFile(path, &summary); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "summary.json"), summary.Bytes(), 0600)
}

func median(values []int64) float64 {
	slices.Sort(values)
	n := len(values)
	return (float64(values[(n-1)/2]) + float64(values[n/2])) / 2
}

func summarizeFile(path string, out io.Writer) error {
	f, e := os.Open(path)
	if e != nil {
		return e
	}
	defer f.Close()
	type group struct {
		first, repeat, client []int64
		hits, checked         int
	}
	groups := map[string]map[string]*group{}
	seen := map[struct {
		r, c string
		t    int
	}]bool{}
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 4096), 16<<20)
	for sc.Scan() {
		var s sample
		if e := json.Unmarshal(sc.Bytes(), &s); e != nil {
			return e
		}
		id := struct {
			r, c string
			t    int
		}{s.Region, s.Condition, s.Trial}
		if s.Region == "" || s.Condition == "" || s.Trial < 1 || seen[id] || len(s.Latency) == 1 || s.ClientNS <= 0 {
			return errors.New("incomplete or duplicate measurement")
		}
		seen[id] = true
		if groups[s.Region] == nil {
			groups[s.Region] = map[string]*group{}
		}
		g := groups[s.Region][s.Condition]
		if g == nil {
			g = &group{}
			groups[s.Region][s.Condition] = g
		}
		g.client = append(g.client, s.ClientNS)
		if len(s.Latency) > 1 {
			g.first = append(g.first, s.Latency[0])
			g.repeat = append(g.repeat, s.Latency[1:]...)
		}
		if s.Cached != nil {
			g.checked++
			if *s.Cached {
				g.hits++
			}
		}
	}
	if e := sc.Err(); e != nil {
		return e
	}
	if len(groups) == 0 {
		return errors.New("empty sample file")
	}
	result := map[string]map[string]any{}
	for region, cs := range groups {
		result[region] = map[string]any{}
		for cond, g := range cs {
			stats := map[string]any{"n": len(g.client)}
			if len(g.first) > 0 {
				stats["first_median_ns"] = median(g.first)
				stats["first_min_ns"] = g.first[0]
				stats["first_max_ns"] = g.first[len(g.first)-1]
				stats["repeat_median_ns"] = median(g.repeat)
			} else {
				stats["client_median_ns"] = median(g.client)
			}
			if g.checked > 0 {
				stats["verified_hits"] = g.hits
			}
			result[region][cond] = stats
		}
	}
	enc := json.NewEncoder(out)
	enc.SetIndent("", "  ")
	return enc.Encode(result)
}
