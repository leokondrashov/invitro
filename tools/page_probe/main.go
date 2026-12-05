// Command page_probe prepares vHive function snapshots and benchmarks lazy restores.
package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
)

type Function struct {
	Name        string          `json:"name"`
	Revision    string          `json:"revision,omitempty"`
	Image       string          `json:"image"`
	Stargz      string          `json:"stargz"`
	Proto       string          `json:"proto"`
	Method      string          `json:"method"`
	Request     json.RawMessage `json:"request,omitempty"`
	RequestFile string          `json:"request_file,omitempty"`
	Env         []string        `json:"env,omitempty"`
	Args        []string        `json:"args,omitempty"`
	Port        int             `json:"port,omitempty"`
	// Optional instrumentation for a guest returning the page-probe measurement.
	TimingField string `json:"timing_field,omitempty"`
	ChunkKey    string `json:"chunk_key,omitempty"`
	FirstByte   *uint8 `json:"first_byte,omitempty"`
	fixtureMD5  string // Set only for run-generated page fixtures.
}

type Catalog struct {
	Functions []Function `json:"functions"`
	StoreDir  string     `json:"store_dir,omitempty"`
}

var safeName = regexp.MustCompile("^[a-z0-9][a-z0-9-]{0,100}$")

func loadCatalog(path string) (Catalog, error) {
	var c Catalog
	path, err := filepath.Abs(path)
	if err != nil {
		return c, err
	}
	b, e := os.ReadFile(path)
	if e != nil {
		return c, e
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if e = dec.Decode(&c); e != nil {
		return c, e
	}
	if e = dec.Decode(new(any)); e != io.EOF {
		return c, errors.New("unexpected trailing JSON")
	}
	if c.StoreDir != "" && !filepath.IsAbs(c.StoreDir) {
		c.StoreDir = filepath.Join(filepath.Dir(path), c.StoreDir)
	}
	names, revs, images := map[string]bool{}, map[string]bool{}, map[string]string{}
	if len(c.Functions) == 0 {
		return c, errors.New("empty function catalog")
	}
	for i := range c.Functions {
		f := &c.Functions[i]
		if f.Revision == "" {
			f.Revision = "cold-" + f.Name + "-0"
		}
		if !safeName.MatchString(f.Name) || !safeName.MatchString(f.Revision) || f.Revision == "base" || names[f.Name] || revs[f.Revision] {
			return c, fmt.Errorf("invalid or repeated function name/revision %q/%q", f.Name, f.Revision)
		}
		names[f.Name], revs[f.Revision] = true, true
		if f.Image == "" || f.Stargz == "" || f.Method == "" || f.Proto == "" {
			return c, fmt.Errorf("%s requires image, stargz, proto and method", f.Name)
		}
		if old := images[f.Image]; old != "" && old != f.Stargz {
			return c, fmt.Errorf("%s has conflicting guest images", f.Image)
		}
		images[f.Image] = f.Stargz
		if f.Port == 0 {
			f.Port = 50051
		}
		if f.Port < 1 || f.Port > 65535 {
			return c, fmt.Errorf("%s: invalid port", f.Name)
		}
		if f.ChunkKey != "" {
			k, e := hex.DecodeString(f.ChunkKey)
			if e != nil || len(k) != 16 || f.ChunkKey != strings.ToLower(f.ChunkKey) {
				return c, fmt.Errorf("%s: invalid 4 KiB chunk key", f.Name)
			}
		}
		resolve := func(p string) string {
			p = os.ExpandEnv(p)
			if filepath.IsAbs(p) {
				return p
			}
			return filepath.Join(filepath.Dir(path), p)
		}
		f.Proto = resolve(f.Proto)
		if _, e = os.Stat(f.Proto); e != nil {
			return c, e
		}
		if f.RequestFile != "" {
			if len(f.Request) > 0 {
				return c, fmt.Errorf("%s: choose one request source", f.Name)
			}
			f.Request, e = os.ReadFile(resolve(f.RequestFile))
			if e != nil {
				return c, e
			}
			f.RequestFile = ""
		}
		if len(f.Request) == 0 {
			f.Request = json.RawMessage("{}")
		}
		if !json.Valid(f.Request) {
			return c, fmt.Errorf("%s: invalid request JSON", f.Name)
		}
	}
	return c, nil
}

func (c Catalog) selectNames(list string) ([]Function, error) {
	if list == "" {
		return c.Functions, nil
	}
	var out []Function
	for _, n := range strings.Split(list, ",") {
		i := slices.IndexFunc(c.Functions, func(f Function) bool { return f.Name == n })
		if i < 0 || slices.ContainsFunc(out, func(f Function) bool { return f.Name == n }) {
			return nil, fmt.Errorf("unknown or repeated function %q", n)
		}
		out = append(out, c.Functions[i])
	}
	return out, nil
}

func functionNames(functions []Function) []string {
	names := make([]string, len(functions))
	for i, f := range functions {
		names[i] = f.Name
	}
	return names
}

func writeJSON(path string, v any) error {
	b, e := json.MarshalIndent(v, "", "  ")
	if e != nil {
		return e
	}
	return os.WriteFile(path, append(b, '\n'), 0600)
}

func randomID() (string, error) {
	var b [8]byte
	_, e := rand.Read(b[:])
	return hex.EncodeToString(b[:]), e
}

// Reserve the final directory exclusively, including for paths ending in '/'.
func createOutputDir(path string) error {
	path = filepath.Clean(path)
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	if err := os.Mkdir(path, 0700); err != nil {
		if errors.Is(err, os.ErrExist) {
			return fmt.Errorf("output path %q already exists; choose a new -out directory: %w", path, err)
		}
		return err
	}
	return nil
}

func execute(ctx context.Context, args []string) (err error) {
	if len(args) == 0 {
		return errors.New("usage: page_probe prepare|run|sweep|summarize [flags]")
	}
	cmd := args[0]
	if cmd == "--help" || cmd == "-h" || cmd == "help" {
		fmt.Fprintln(os.Stdout, "usage: page_probe prepare|run|sweep|summarize [flags]")
		return nil
	}
	fs := flag.NewFlagSet(cmd, flag.ContinueOnError)
	if cmd == "summarize" {
		if e := fs.Parse(args[1:]); e != nil {
			return e
		}
		if fs.NArg() != 1 {
			return errors.New("usage: page_probe summarize samples.jsonl")
		}
		return summarizeFile(fs.Arg(0), os.Stdout)
	}
	if cmd != "prepare" && cmd != "run" && cmd != "sweep" {
		return fmt.Errorf("unknown command %q", cmd)
	}
	config := fs.String("config", "", "JSON function catalog")
	out := fs.String("out", "", "new directory for logs and results")
	storeDir := fs.String("store-dir", "", "local MinIO data directory (prepare defaults to OUT/store; run and sweep reuse the catalog store)")
	var warmers, probes, base, pages string
	var trials int
	var groupProbes bool
	if cmd == "run" {
		fs.StringVar(&warmers, "warmers", "", "comma-separated function names (default all)")
		fs.StringVar(&probes, "probes", "", "comma-separated probe names (default all)")
		fs.BoolVar(&groupProbes, "group-probes", false, "measure probes in order on one relay per condition (default: independent caches)")
	}
	if cmd == "sweep" {
		fs.StringVar(&warmers, "warmers", "", "comma-separated catalog functions to run before probing (default: the fixture itself)")
		fs.StringVar(&base, "base", "", "prepared probe function (defaults to the sole catalog entry)")
		fs.StringVar(&pages, "pages", "", "comma-separated content MD5s or 4096-byte files, or @list")
	}
	if cmd == "run" || cmd == "sweep" {
		fs.IntVar(&trials, "trials", 3, "paired measurements per warmer and probe")
	}
	if e := fs.Parse(args[1:]); e != nil {
		return e
	}
	if *config == "" || *out == "" || fs.NArg() != 0 {
		return errors.New("supply -config and -out")
	}
	c, e := loadCatalog(*config)
	if e != nil {
		return e
	}
	ws, e := c.selectNames(warmers)
	if e != nil {
		return e
	}
	ps, e := c.selectNames(probes)
	if e != nil {
		return e
	}
	if cmd == "sweep" {
		ps, e = c.selectNames(base)
		if e != nil {
			return e
		}
		if len(ps) != 1 || pages == "" {
			return errors.New("sweep requires one base probe and -pages")
		}
		if ps[0].TimingField == "" {
			return errors.New("base probe requires a timing_field")
		}
	}
	if cmd != "prepare" && trials < 1 {
		return errors.New("trials must be positive")
	}
	localStore, e := minioStoreDir(cmd, *out, *storeDir, c.StoreDir, os.Getenv("MINIO_ENDPOINT"))
	if e != nil {
		return e
	}
	host, e := newHost(ctx, c, localStore != "")
	if e != nil {
		return e
	}
	if e = createOutputDir(*out); e != nil {
		return e
	}
	if localStore != "" {
		localStore, e = filepath.Abs(localStore)
		if e != nil {
			return e
		}
		stop, e := host.startMinIO(localStore, *out, cmd == "prepare")
		if e != nil {
			return e
		}
		defer func() { err = errors.Join(err, stop()) }()
		c.StoreDir = localStore
		if cmd == "prepare" {
			absOut, e := filepath.Abs(*out)
			if e != nil {
				return e
			}
			c.StoreDir, e = filepath.Rel(absOut, localStore)
			if e != nil {
				return e
			}
		}
	} else {
		c.StoreDir = ""
		fmt.Fprintln(os.Stderr, "Using external MinIO at", host.store, "(MINIO_ENDPOINT is set)")
	}
	if cmd == "run" {
		if e = writeJSON(filepath.Join(*out, "catalog.json"), c); e != nil {
			return e
		}
		settings := map[string]any{"worker": host.worker, "relay_endpoint": host.endpoint, "minio_endpoint": host.store, "group_probes": groupProbes, "trials": trials, "warmers": functionNames(ws), "probes": functionNames(ps)}
		if e = writeJSON(filepath.Join(*out, "run.json"), settings); e != nil {
			return e
		}
	}
	if e = host.install(); e != nil {
		return e
	}
	defer func() { err = errors.Join(err, host.cleanup()) }()
	if cmd == "prepare" {
		return host.prepare(c, *out)
	}
	if cmd == "sweep" {
		if warmers == "" {
			ws = nil
		}
		return host.sweep(ps[0], ws, pages, trials, *out)
	}
	return host.measure(ws, ps, trials, groupProbes, *out)
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if e := execute(ctx, os.Args[1:]); e != nil {
		if errors.Is(e, flag.ErrHelp) {
			return
		}
		fmt.Fprintln(os.Stderr, e)
		os.Exit(1)
	}
}
