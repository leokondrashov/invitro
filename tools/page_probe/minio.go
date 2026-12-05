package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

const minioImage = "docker.io/pgsty/minio@sha256:b6bfe7239bfc83fb90d31612d9704d86039dd714f7904b3f1ad68f211e602372"
const minioSHA = "2fd48aa1ba7c667fb381141c16ac874592af09183a38d40eb25b8383a19e3c0c"

func minioStoreDir(cmd, out, override, saved, endpoint string) (string, error) {
	switch {
	case override != "":
		return override, nil
	case endpoint != "":
		return "", nil // Externally managed server.
	case cmd == "prepare":
		return filepath.Join(out, "store"), nil
	case saved != "":
		return saved, nil
	default:
		return "", errors.New("catalog has no local store; supply -store-dir or an external MINIO_ENDPOINT")
	}
}

func minioBinary(ctx context.Context) (string, error) {
	if bin := os.Getenv("MINIO_BIN"); bin != "" {
		return exec.LookPath(bin)
	}
	if bin, e := exec.LookPath("minio"); e == nil {
		return bin, nil
	}
	cache, e := os.UserCacheDir()
	if e != nil {
		return "", e
	}
	dir := filepath.Join(cache, "page_probe", minioSHA)
	bin := filepath.Join(dir, "minio")
	if _, e := exec.LookPath(bin); e == nil {
		return bin, nil
	}
	if e = os.MkdirAll(dir, 0700); e != nil {
		return "", e
	}
	tmp, e := os.MkdirTemp(dir, "extract-")
	if e != nil {
		return "", e
	}
	defer os.RemoveAll(tmp)
	docker := "docker"
	var prefix []string
	if _, e = command(ctx, nil, nil, docker, "info", "--format", "{{.ServerVersion}}"); e != nil {
		docker = "sudo"
		prefix = []string{"-n", "docker"}
	}
	run := func(ctx context.Context, args ...string) ([]byte, error) {
		return command(ctx, nil, nil, docker, append(prefix, args...)...)
	}
	fmt.Fprintln(os.Stderr, "Getting MinIO from", minioImage)
	id, e := run(ctx, "create", "--platform", "linux/amd64", minioImage)
	if e != nil {
		return "", fmt.Errorf("get MinIO with Docker or set MINIO_BIN: %w", e)
	}
	cid := strings.TrimSpace(string(id))
	defer func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if _, err := run(cleanup, "rm", "-v", cid); err != nil {
			fmt.Fprintln(os.Stderr, err)
		}
	}()
	extracted := filepath.Join(tmp, "minio")
	if _, e = run(ctx, "cp", cid+":/usr/bin/minio", extracted); e != nil {
		return "", e
	}
	f, e := os.Open(extracted)
	if e != nil {
		return "", e
	}
	sum := sha256.New()
	_, e = io.Copy(sum, f)
	f.Close()
	if e != nil {
		return "", e
	}
	if fmt.Sprintf("%x", sum.Sum(nil)) != minioSHA {
		return "", errors.New("unexpected SHA256 for MinIO binary from pinned image")
	}
	return bin, os.Rename(extracted, bin)
}

// Select the controller interface used to reach the relay. The UDP dial only
// selects a route; the relay has not started yet.
func minioAddress(relay string) (string, error) {
	addr := os.Getenv("MINIO_LISTEN")
	if addr == "" {
		conn, e := net.Dial("udp", relay)
		if e != nil {
			return "", e
		}
		addr = net.JoinHostPort(conn.LocalAddr().(*net.UDPAddr).IP.String(), "0")
		conn.Close()
	}
	l, e := net.Listen("tcp", addr)
	if e != nil {
		return "", e
	}
	defer l.Close()
	bound := l.Addr().(*net.TCPAddr)
	if bound.IP.IsUnspecified() {
		return "", errors.New("MINIO_LISTEN requires a worker-reachable controller address")
	}
	return bound.String(), nil
}

func (h *host) startMinIO(dir, out string, create bool) (func() error, error) {
	if create {
		if e := os.MkdirAll(dir, 0700); e != nil {
			return nil, e
		}
	} else {
		if _, e := os.Stat(filepath.Join(dir, ".minio.sys")); e != nil {
			return nil, fmt.Errorf("open prepared MinIO store %s: %w", dir, e)
		}
	}
	lock, e := os.Open(dir)
	if e != nil {
		return nil, e
	}
	if e = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); e != nil {
		lock.Close()
		return nil, fmt.Errorf("lock MinIO store %s: %w", dir, e)
	}
	stop, e := h.launchMinIO(dir, out, lock)
	if e != nil {
		lock.Close()
		return nil, e
	}
	return func() error { return errors.Join(stop(), lock.Close()) }, nil
}

func (h *host) launchMinIO(dir, out string, lock *os.File) (func() error, error) {
	binary, e := minioBinary(h.ctx)
	if e != nil {
		return nil, e
	}
	h.store, e = minioAddress(h.endpoint)
	if e != nil {
		return nil, e
	}
	h.user = "pageprobe"
	var secret [32]byte
	if _, e = rand.Read(secret[:]); e != nil {
		return nil, e
	}
	h.password = fmt.Sprintf("%x", secret[:])
	logPath := filepath.Join(out, "minio.log")
	log, e := os.OpenFile(logPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if e != nil {
		return nil, e
	}
	cmd := exec.Command(binary, "server", dir, "--address", h.store, "--console-address", "127.0.0.1:0")
	cmd.Env = append(os.Environ(), "MINIO_ROOT_USER="+h.user, "MINIO_ROOT_PASSWORD="+h.password)
	// Retain the data directory lock until the server itself exits.
	cmd.ExtraFiles = []*os.File{lock}
	cmd.Stdout, cmd.Stderr = log, log
	e = cmd.Start()
	log.Close()
	if e != nil {
		return nil, e
	}
	done := make(chan struct{})
	var exitErr error
	go func() {
		exitErr = cmd.Wait()
		close(done)
	}()
	stop := func() error {
		select {
		case <-done:
			return fmt.Errorf("MinIO exited early (%v), see %s", exitErr, logPath)
		default:
		}
		if e := cmd.Process.Signal(syscall.SIGTERM); e != nil && !errors.Is(e, os.ErrProcessDone) {
			return e
		}
		select {
		case <-done:
			return exitErr
		case <-time.After(15 * time.Second):
			cmd.Process.Kill()
			<-done
			return fmt.Errorf("MinIO shutdown timed out; see %s", logPath)
		}
	}
	fmt.Fprintln(os.Stderr, "Starting MinIO at", h.store, "using", dir)
	startup, cancel := context.WithTimeout(h.ctx, 45*time.Second)
	defer cancel()
	url := "http://" + h.store + "/minio/health/ready"
	client := http.Client{Timeout: time.Second}
	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-done:
			return nil, fmt.Errorf("MinIO startup failed (%v), see %s", exitErr, logPath)
		case <-startup.Done():
			return nil, errors.Join(fmt.Errorf("waiting for MinIO at %s: %w (see %s)", h.store, startup.Err(), logPath), stop())
		case <-ticker.C:
			req, e := http.NewRequestWithContext(startup, http.MethodGet, url, nil)
			if e != nil {
				return nil, errors.Join(e, stop())
			}
			resp, e := client.Do(req)
			if e != nil {
				continue
			}
			resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				continue
			}
			// Check credentials as well as readiness before giving the endpoint to the worker.
			if _, e = h.mcInput(startup, nil, "ls", "pageprobe/"); e != nil {
				return nil, errors.Join(e, stop())
			}
			if _, e = h.ssh(startup, nil, "curl", "-fsS", "--max-time", "5", url); e != nil {
				return nil, errors.Join(fmt.Errorf("worker cannot reach MinIO at %s: %w", h.store, e), stop())
			}
			return stop, nil
		}
	}
}
