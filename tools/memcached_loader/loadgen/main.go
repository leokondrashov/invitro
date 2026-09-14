// Command loadgen is a memcached client that stresses server-side CPU and
// continuously reports tail latency, following the methodology used by
// Caladan/mutilate-style benchmarks:
//
//   - Open-loop-ish request generation: each connection schedules its next
//     request at an independently-drawn Poisson arrival time rather than
//     "sleep after the previous response", so a slowdown on the server
//     shows up as growing latency instead of being silently absorbed by
//     the client (coordinated omission).
//   - Latency is measured from the *intended* send time, not the actual
//     send time, so any queueing caused by server contention is captured.
//   - Percentiles (p50/p99/p99.9) are printed on a fixed wall-clock
//     interval for the whole run, so a mid-run latency spike (e.g. caused
//     by a co-located interference workload stealing cycles) is visible
//     in the time series rather than averaged away.
//
// The workload itself (tiny keys/values, GET-heavy) is chosen to make
// memcached CPU-bound (hashing, locking, per-packet overhead) rather than
// memory-bandwidth-bound.
package main

import (
	"bufio"
	"bytes"
	"context"
	"flag"
	"fmt"
	"io"
	"log"
	"math/rand"
	"net"
	"os"
	"os/signal"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

var (
	opsTotal uint64
	errTotal uint64
)

var (
	getCmdPrefix = []byte("get ")
	setCmdPrefix = []byte("set ")
	setMidFixed  = []byte(" 0 0 ")
	crlf         = []byte("\r\n")
)

func main() {
	addr := flag.String("addr", "memcached:11211", "memcached server host:port")
	conns := flag.Int("conns", 64, "number of persistent TCP connections (independent Poisson arrival streams)")
	rate := flag.Float64("rate", 200000, "aggregate open-loop target request rate (ops/sec) for this pod")
	getRatio := flag.Float64("get-ratio", 0.9, "fraction of requests that are GET (remainder are SET)")
	keyspace := flag.Int("keyspace", 100000, "number of distinct keys in the working set")
	valueSize := flag.Int("value-size", 64, "value size in bytes (kept small on purpose: stress per-op CPU, not memory bandwidth)")
	reportInterval := flag.Duration("report-interval", time.Second, "interval for latency/throughput summary lines")
	sampleRate := flag.Float64("sample-rate", 0.02, "fraction of requests sampled for latency percentiles")
	duration := flag.Duration("duration", 0, "stop automatically after this long (0 = run until SIGINT/SIGTERM)")
	warmup := flag.Bool("warmup", true, "pre-populate the keyspace with SET before the measured phase, so GETs mostly hit")
	flag.Parse()

	if *conns <= 0 {
		log.Fatal("-conns must be > 0")
	}
	if *keyspace <= 0 {
		log.Fatal("-keyspace must be > 0")
	}
	ratePerConn := *rate / float64(*conns)

	keys := make([][]byte, *keyspace)
	for i := range keys {
		keys[i] = []byte(fmt.Sprintf("mcldr:%d", i))
	}
	value := bytes.Repeat([]byte("A"), *valueSize)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	go func() {
		<-sigCh
		log.Println("signal received, shutting down...")
		cancel()
	}()
	if *duration > 0 {
		go func() {
			select {
			case <-time.After(*duration):
				log.Printf("duration %s elapsed, shutting down...", *duration)
				cancel()
			case <-ctx.Done():
			}
		}()
	}

	if *warmup {
		log.Printf("warming up %d keys at %s...", *keyspace, *addr)
		if err := warmupFill(ctx, *addr, keys, value); err != nil {
			log.Fatalf("warmup failed: %v", err)
		}
		log.Println("warmup complete")
	}

	sampleN := 0
	if *sampleRate > 0 {
		sampleN = int(1 / *sampleRate)
		if sampleN < 1 {
			sampleN = 1
		}
	}

	samples := make(chan time.Duration, 1<<20)

	var wg sync.WaitGroup
	for i := 0; i < *conns; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			runWorker(ctx, id, *addr, ratePerConn, *getRatio, keys, value, sampleN, samples)
		}(i)
	}

	reportDone := make(chan struct{})
	go func() {
		defer close(reportDone)
		runReporter(ctx, *reportInterval, samples)
	}()

	wg.Wait()
	cancel()
	<-reportDone
	log.Println("stopped")
}

// runWorker owns one persistent TCP connection and issues requests on an
// independent Poisson arrival schedule at ratePerConn ops/sec.
func runWorker(ctx context.Context, id int, addr string, ratePerConn, getRatio float64, keys [][]byte, value []byte, sampleN int, samples chan<- time.Duration) {
	rng := rand.New(rand.NewSource(time.Now().UnixNano() ^ int64(id)<<32))
	scratch := make([]byte, len(value)+64)
	valueLenStr := []byte(strconv.Itoa(len(value)))

	conn := dialWithRetry(ctx, addr)
	if conn == nil {
		return
	}
	defer conn.Close()
	r := bufio.NewReader(conn)
	w := bufio.NewWriter(conn)

	next := time.Now()
	counter := 0
	for {
		select {
		case <-ctx.Done():
			return
		default:
		}

		interArrival := time.Duration(rng.ExpFloat64() / ratePerConn * float64(time.Second))
		next = next.Add(interArrival)
		if d := time.Until(next); d > 0 {
			t := time.NewTimer(d)
			select {
			case <-t.C:
			case <-ctx.Done():
				t.Stop()
				return
			}
		}

		counter++
		sample := sampleN > 0 && counter%sampleN == 0
		key := keys[rng.Intn(len(keys))]

		var err error
		if rng.Float64() < getRatio {
			err = doGet(w, r, key, scratch)
		} else {
			err = doSet(w, r, key, value, valueLenStr)
		}
		end := time.Now()

		if err != nil {
			atomic.AddUint64(&errTotal, 1)
			conn.Close()
			conn = dialWithRetry(ctx, addr)
			if conn == nil {
				return
			}
			r = bufio.NewReader(conn)
			w = bufio.NewWriter(conn)
			continue
		}

		atomic.AddUint64(&opsTotal, 1)
		if sample {
			lat := end.Sub(next)
			if lat < 0 {
				lat = 0
			}
			select {
			case samples <- lat:
			default:
				// channel full: drop the sample rather than block the hot path.
			}
		}
	}
}

func doGet(w *bufio.Writer, r *bufio.Reader, key []byte, scratch []byte) error {
	if _, err := w.Write(getCmdPrefix); err != nil {
		return err
	}
	if _, err := w.Write(key); err != nil {
		return err
	}
	if _, err := w.Write(crlf); err != nil {
		return err
	}
	if err := w.Flush(); err != nil {
		return err
	}

	line, err := r.ReadString('\n')
	if err != nil {
		return err
	}
	switch {
	case strings.HasPrefix(line, "VALUE"):
		fields := strings.Fields(line)
		if len(fields) < 4 {
			return fmt.Errorf("malformed VALUE line: %q", line)
		}
		n, err := strconv.Atoi(fields[3])
		if err != nil {
			return fmt.Errorf("bad length in VALUE line: %q", line)
		}
		need := n + 2 // data + trailing \r\n
		buf := scratch
		if need > len(buf) {
			buf = make([]byte, need)
		} else {
			buf = buf[:need]
		}
		if _, err := io.ReadFull(r, buf); err != nil {
			return err
		}
		end, err := r.ReadString('\n')
		if err != nil {
			return err
		}
		if !strings.HasPrefix(end, "END") {
			return fmt.Errorf("expected END, got %q", end)
		}
		return nil
	case strings.HasPrefix(line, "END"):
		return nil // cache miss
	default:
		return fmt.Errorf("unexpected GET response: %q", line)
	}
}

func doSet(w *bufio.Writer, r *bufio.Reader, key, value, valueLenStr []byte) error {
	if _, err := w.Write(setCmdPrefix); err != nil {
		return err
	}
	if _, err := w.Write(key); err != nil {
		return err
	}
	if _, err := w.Write(setMidFixed); err != nil {
		return err
	}
	if _, err := w.Write(valueLenStr); err != nil {
		return err
	}
	if _, err := w.Write(crlf); err != nil {
		return err
	}
	if _, err := w.Write(value); err != nil {
		return err
	}
	if _, err := w.Write(crlf); err != nil {
		return err
	}
	if err := w.Flush(); err != nil {
		return err
	}

	line, err := r.ReadString('\n')
	if err != nil {
		return err
	}
	if !strings.HasPrefix(line, "STORED") {
		return fmt.Errorf("unexpected SET response: %q", line)
	}
	return nil
}

func dialWithRetry(ctx context.Context, addr string) net.Conn {
	backoff := 100 * time.Millisecond
	for {
		d := net.Dialer{Timeout: 3 * time.Second}
		conn, err := d.DialContext(ctx, "tcp", addr)
		if err == nil {
			if tc, ok := conn.(*net.TCPConn); ok {
				tc.SetNoDelay(true)
			}
			return conn
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(backoff):
		}
		if backoff < 3*time.Second {
			backoff *= 2
		}
	}
}

func warmupFill(ctx context.Context, addr string, keys [][]byte, value []byte) error {
	conn := dialWithRetry(ctx, addr)
	if conn == nil {
		return fmt.Errorf("cancelled before connecting")
	}
	defer conn.Close()
	r := bufio.NewReader(conn)
	w := bufio.NewWriter(conn)
	valueLenStr := []byte(strconv.Itoa(len(value)))
	for _, key := range keys {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}
		if err := doSet(w, r, key, value, valueLenStr); err != nil {
			return err
		}
	}
	return nil
}

func percentiles(samples []time.Duration) (p50, p99, p999, max time.Duration) {
	if len(samples) == 0 {
		return 0, 0, 0, 0
	}
	sort.Slice(samples, func(i, j int) bool { return samples[i] < samples[j] })
	idx := func(p float64) time.Duration {
		i := int(p * float64(len(samples)-1))
		return samples[i]
	}
	return idx(0.50), idx(0.99), idx(0.999), samples[len(samples)-1]
}

// runReporter prints one CSV line per report interval for the whole run,
// so a latency spike triggered mid-run by an external interference
// workload is visible in the time series rather than smoothed into a
// single end-of-run average.
func runReporter(ctx context.Context, interval time.Duration, samples <-chan time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	start := time.Now()
	lastTime := start
	var lastOps, lastErrs uint64
	var buf []time.Duration

	fmt.Println("time_s,qps,err_per_s,p50_us,p99_us,p999_us,max_us,samples")

	report := func(now time.Time) {
		ops := atomic.LoadUint64(&opsTotal)
		errs := atomic.LoadUint64(&errTotal)
		elapsed := now.Sub(lastTime).Seconds()
		if elapsed <= 0 {
			elapsed = 1e-9
		}
		qps := float64(ops-lastOps) / elapsed
		errRate := float64(errs-lastErrs) / elapsed

	drain:
		for {
			select {
			case s := <-samples:
				buf = append(buf, s)
			default:
				break drain
			}
		}

		p50, p99, p999, max := percentiles(buf)
		fmt.Printf("%.0f,%.0f,%.1f,%d,%d,%d,%d,%d\n",
			now.Sub(start).Seconds(), qps, errRate,
			p50.Microseconds(), p99.Microseconds(), p999.Microseconds(), max.Microseconds(), len(buf))

		buf = buf[:0]
		lastOps, lastErrs, lastTime = ops, errs, now
	}

	for {
		select {
		case <-ctx.Done():
			report(time.Now())
			return
		case s := <-samples:
			buf = append(buf, s)
		case now := <-ticker.C:
			report(now)
		}
	}
}
