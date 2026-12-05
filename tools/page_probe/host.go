package main

import (
	"bytes"
	"context"
	"crypto/md5"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

//go:embed worker.sh
var workerScript []byte

type host struct {
	ctx                       context.Context
	catalog                   Catalog
	worker, endpoint          string
	store, user, password     string
	relay, converter, grpcurl string
	dir, session              string
}

func env(key, def string) string {
	if s := os.Getenv(key); s != "" {
		return s
	}
	return def
}

func newHost(ctx context.Context, c Catalog, managed bool) (*host, error) {
	h := &host{
		ctx: ctx, catalog: c,
		worker: os.Getenv("WORKER"), endpoint: os.Getenv("RELAY_ENDPOINT"),
		store: os.Getenv("MINIO_ENDPOINT"), user: os.Getenv("MINIO_ACCESS_KEY"), password: os.Getenv("MINIO_SECRET_KEY"),
		relay: env("RELAY_BIN", "relay"), converter: env("CONVERTER_BIN", "snapshot_converter"), grpcurl: env("GRPCURL", "grpcurl"),
	}
	if h.worker == "" || strings.HasPrefix(h.worker, "-") {
		return nil, errors.New("set WORKER to the worker SSH destination")
	}
	if _, _, e := net.SplitHostPort(h.endpoint); e != nil {
		return nil, fmt.Errorf("RELAY_ENDPOINT requires host:port: %w", e)
	}
	if !managed {
		if _, _, e := net.SplitHostPort(h.store); e != nil {
			return nil, fmt.Errorf("MINIO_ENDPOINT requires host:port: %w", e)
		}
		if h.user == "" || h.password == "" || strings.ContainsAny(h.user+h.password, ";\n") {
			return nil, errors.New("external MinIO requires MINIO_ACCESS_KEY and MINIO_SECRET_KEY (no semicolons or newlines)")
		}
	}
	var e error
	h.relay, e = exec.LookPath(h.relay)
	return h, e
}

func command(ctx context.Context, input []byte, extraEnv []string, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Stdin = bytes.NewReader(input)
	cmd.Env = append(os.Environ(), extraEnv...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	b, e := cmd.Output()
	if e != nil {
		return nil, fmt.Errorf("%s: %w: %s", name, e, strings.TrimSpace(stderr.String()))
	}
	return b, nil
}

func quote(s string) string { return "'" + strings.ReplaceAll(s, "'", "'\"'\"'") + "'" }

func (h *host) ssh(ctx context.Context, input []byte, args ...string) ([]byte, error) {
	quoted := make([]string, len(args))
	for i, s := range args {
		quoted[i] = quote(s)
	}
	return command(ctx, input, nil, "ssh", "-oBatchMode=yes", "-oConnectTimeout=5", "--", h.worker, strings.Join(quoted, " "))
}

func (h *host) put(name string, b []byte) error {
	_, e := h.ssh(h.ctx, b, "sh", "-c", `umask 077; cat > "$1"`, "_", h.dir+"/"+name)
	return e
}

func (h *host) install() (err error) {
	b, e := h.ssh(h.ctx, nil, "mktemp", "-d", "/tmp/page-probe.XXXXXXXX")
	if e != nil {
		return e
	}
	h.dir = strings.TrimSpace(string(b))
	if !regexp.MustCompile(`^/tmp/page-probe\.[a-zA-Z0-9]{8}$`).MatchString(h.dir) {
		return fmt.Errorf("unexpected worker directory %q", h.dir)
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, h.cleanup())
		}
	}()
	h.session = filepath.Base(h.dir)
	h.session = strings.ReplaceAll(h.session, ".", "-")
	images := map[string]string{}
	for _, f := range h.catalog.Functions {
		images[f.Image] = f.Stargz
	}
	b, e = json.Marshal(images)
	if e != nil {
		return e
	}
	if e = h.put("image_map.json", b); e != nil {
		return e
	}
	if e = h.put("worker.sh", workerScript); e != nil {
		return e
	}
	if e = h.put("relay.env", []byte("MINIO_ARGS="+quote(strings.Join([]string{h.store, h.user, h.password}, ";"))+"\n")); e != nil {
		return e
	}
	_, e = command(h.ctx, nil, nil, "scp", "-q", "-oBatchMode=yes", "--", h.relay, h.worker+":"+h.dir+"/relay")
	return e
}

func (h *host) cleanup() error {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	// A live session may still be flushing its counters.
	_, e := h.ssh(ctx, nil, "sh", "-c", `if tmux has-session -t "=$1" 2>/dev/null; then exit 1; fi; sudo -n rm -rf -- "$2"`, "_", h.session, h.dir)
	return e
}

func (h *host) mc(args ...string) ([]byte, error) {
	return h.mcInput(h.ctx, nil, args...)
}

func (h *host) mcInput(parent context.Context, input []byte, args ...string) ([]byte, error) {
	u := url.URL{Scheme: "http", Host: h.store, User: url.UserPassword(h.user, h.password)}
	ctx, cancel := context.WithTimeout(parent, 30*time.Second)
	defer cancel()
	return command(ctx, input, []string{"MC_HOST_pageprobe=" + u.String()}, "mc", args...)
}

const bucket = "pageprobe/snapshots"

func until(ctx context.Context, d time.Duration, check func() error) error {
	end := time.Now().Add(d)
	for {
		e := check()
		if e == nil {
			return nil
		}
		if time.Now().After(end) {
			return e
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

func (h *host) phase(out string, flags []string, counters bool, body func(string) error) (err error) {
	if e := os.Mkdir(out, 0700); e != nil {
		return e
	}
	id, e := randomID()
	if e != nil {
		return e
	}
	remote := h.dir + "/" + id
	fmt.Fprintln(os.Stderr, "Starting", out)
	args := []string{"bash", h.dir + "/worker.sh", "start", h.dir, id, h.session, h.endpoint}
	if iface := os.Getenv("HOST_IFACE"); iface != "" {
		args = append(args, "-hostIface", iface)
	}
	args = append(args, flags...)
	if _, e = h.ssh(h.ctx, nil, args...); e != nil {
		return e
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		_, e := h.ssh(ctx, nil, "bash", h.dir+"/worker.sh", "stop", h.dir, h.session)
		err = errors.Join(err, e)
		paths := []string{"relay.log"}
		if counters {
			paths = append(paths, "snapshots/hit_rates.csv")
		}
		for _, p := range paths {
			b, e := h.ssh(ctx, nil, "sudo", "-n", "cat", remote+"/"+p)
			if e == nil {
				e = os.WriteFile(filepath.Join(out, filepath.Base(p)), b, 0600)
			}
			err = errors.Join(err, e)
		}
		if err == nil {
			_, err = h.ssh(ctx, nil, "sudo", "-n", "rm", "-rf", "--", remote)
		}
	}()
	if e = until(h.ctx, time.Minute, func() error {
		conn, e := net.DialTimeout("tcp", h.endpoint, time.Second)
		if e == nil {
			conn.Close()
		}
		return e
	}); e != nil {
		return fmt.Errorf("relay startup: %w", e)
	}
	return body(remote)
}

func (h *host) invoke(f Function, out, role string) ([]byte, int64, error) {
	args := []string{"-plaintext", "-max-time", "120", "-H", "image: " + f.Image, "-H", "revision: " + f.Revision + "-" + strings.ReplaceAll(role, "-", "") + "-00001", "-H", fmt.Sprintf("port: %d", f.Port)}
	if len(f.Args) > 0 {
		args = append(args, "-H", "args: "+strings.Join(f.Args, " "))
	}
	if len(f.Env) > 0 {
		args = append(args, "-H", "env: "+strings.Join(f.Env, "|"))
	}
	args = append(args, "-import-path", filepath.Dir(f.Proto), "-proto", filepath.Base(f.Proto))
	args = append(args, "-d", "@", h.endpoint, f.Method)
	start := time.Now()
	b, e := command(h.ctx, f.Request, nil, h.grpcurl, args...)
	elapsed := time.Since(start).Nanoseconds()
	if e != nil {
		return nil, 0, fmt.Errorf("invoke %s: %w", f.Name, e)
	}
	if !json.Valid(b) {
		return nil, 0, fmt.Errorf("%s: invalid RPC reply", f.Name)
	}
	e = os.WriteFile(filepath.Join(out, role+"-"+f.Name+".reply.json"), b, 0600)
	return b, elapsed, e
}

func (h *host) prepare(c Catalog, out string) error {
	if _, e := exec.LookPath(h.converter); e != nil {
		return e
	}
	if _, e := h.mc("mb", "--ignore-existing", bucket); e != nil {
		return e
	}
	files, e := h.mc("ls", bucket+"/")
	if e != nil {
		return e
	}
	if len(bytes.TrimSpace(files)) > 0 {
		return errors.New("prepare needs an empty dedicated snapshots bucket; use run for a prepared store")
	}
	for _, phase := range []string{"capture", "working-sets"} {
		dir := filepath.Join(out, phase)
		flags := []string{"-upf", "-wsRecording", "-j", "16"}
		if phase == "capture" {
			flags = append(flags, "-ws", "-baseSnap")
		}
		e := h.phase(dir, flags, false, func(remote string) error {
			for _, f := range c.Functions {
				if _, _, e := h.invoke(f, dir, phase); e != nil {
					return e
				}
				prefix := bucket + "/" + f.Revision + "/"
				if phase == "capture" {
					if e := until(h.ctx, 2*time.Minute, func() error { _, e := h.mc("stat", prefix+"mem_file"); return e }); e != nil {
						return e
					}
				} else {
					path := filepath.Join(dir, f.Name+".pfn.csv")
					if e := until(h.ctx, 2*time.Minute, func() error {
						b, e := h.mc("cat", prefix+"working_set_pages")
						if e != nil {
							return e
						}
						if !hasWorkingSet(b) {
							return fmt.Errorf("%s: empty or invalid PFN trace", f.Name)
						}
						local, e := h.ssh(h.ctx, nil, "sudo", "-n", "cat", remote+"/snapshots/"+f.Revision+"/working_set_pages")
						if e != nil {
							return e
						}
						if !bytes.Equal(local, b) {
							return fmt.Errorf("%s: waiting for recorded working set upload", f.Name)
						}
						return os.WriteFile(path, b, 0600)
					}); e != nil {
						return e
					}
				}
			}
			return nil
		})
		if e != nil {
			return e
		}
	}
	log, e := os.OpenFile(filepath.Join(out, "converter.log"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if e != nil {
		return e
	}
	defer log.Close()
	args := []string{
		"-minioURL", h.store, "-minioAccessKey", h.user, "-minioSecretKey", h.password,
		"-baseDir", filepath.Join(out, "convert"), "-chunkSize", "4096", "-mode", "none", "-workers", "1",
	}
	// Earlier converter releases lack -lazy. Keep those binaries usable and
	// make the extra memory-file readback visible when they are selected.
	usage, err := exec.CommandContext(h.ctx, h.converter, "-h").CombinedOutput()
	if err != nil {
		return fmt.Errorf("checking snapshot converter flags: %w", err)
	}
	if slices.Contains(strings.Fields(string(usage)), "-lazy") {
		args = append(args, "-lazy")
		fmt.Fprintln(os.Stderr, "Converting snapshots lazily; see", log.Name())
	} else {
		fmt.Fprintln(os.Stderr, "Converter lacks -lazy and will rebuild the local memory file; see", log.Name())
	}
	cmd := exec.CommandContext(h.ctx, h.converter, args...)
	cmd.Stdout, cmd.Stderr = log, log
	if e = cmd.Run(); e != nil {
		return fmt.Errorf("snapshot conversion: %w (see %s)", e, log.Name())
	}
	for _, f := range c.Functions {
		if e = h.checkSnapshot(f); e != nil {
			return e
		}
		dir := filepath.Join(out, "working-sets")
		trace, err := os.ReadFile(filepath.Join(dir, f.Name+".pfn.csv"))
		if err != nil {
			return err
		}
		prefix := bucket + "/" + f.Revision + "/"
		recipe, err := h.mc("cat", prefix+"recipe_file")
		if err != nil {
			return err
		}
		hashes, err := workingSetHashes(trace, recipe)
		if err != nil {
			return fmt.Errorf("%s: %w", f.Name, err)
		}
		path := filepath.Join(dir, f.Name+".csv")
		if err := os.WriteFile(path, hashes, 0600); err != nil {
			return err
		}
	}
	path := filepath.Join(out, "catalog.json")
	if e = writeJSON(path, c); e != nil {
		return e
	}
	if _, e = h.mc("cp", path, bucket+"/page-probe-catalog.json"); e != nil {
		return e
	}
	fmt.Fprintln(os.Stderr, "Prepared", len(c.Functions), "function(s). Catalog:", path)
	return nil
}

// The UFFD recorder writes UINT64_MAX for a fault without a backing offset.
func hasWorkingSet(trace []byte) bool {
	_, err := workingSetPFNs(trace)
	return err == nil
}

func workingSetPFNs(trace []byte) ([]uint64, error) {
	rows := bytes.Split(bytes.TrimSpace(trace), []byte("\n"))
	if string(rows[0]) != "pfn" {
		return nil, errors.New("expected pfn header")
	}
	var pages []uint64
	for _, row := range rows[1:] {
		pfn, err := strconv.ParseUint(string(row), 10, 64)
		if err != nil {
			return nil, err
		}
		if pfn != ^uint64(0) {
			pages = append(pages, pfn)
		}
	}
	if len(pages) == 0 {
		return nil, errors.New("working set has no backed pages")
	}
	return pages, nil
}

func workingSetHashes(trace, recipe []byte) ([]byte, error) {
	if len(recipe) == 0 || len(recipe)%md5.Size != 0 {
		return nil, errors.New("invalid 4 KiB recipe length")
	}
	pages, err := workingSetPFNs(trace)
	if err != nil {
		return nil, err
	}
	hashes := []byte("hash\n")
	for _, pfn := range pages {
		if pfn >= uint64(len(recipe)/md5.Size) {
			return nil, fmt.Errorf("PFN %d outside recipe with %d pages", pfn, len(recipe)/md5.Size)
		}
		offset := int(pfn) * md5.Size
		hashes = hex.AppendEncode(hashes, recipe[offset:offset+md5.Size])
		hashes = append(hashes, '\n')
	}
	return hashes, nil
}
