//go:build linux

package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net"
	"os"
	"sync"
	"syscall"
	"time"

	pb "github.com/vhive-serverless/vSwarm-proto/proto/helloworld"
	"google.golang.org/grpc"
	"google.golang.org/grpc/reflection"
)

const accessCount = 5

type probe struct {
	pb.UnimplementedGreeterServer
	mu   sync.Mutex
	page []byte
}

type measurement struct {
	PageSize  int                `json:"page_size_bytes"`
	LatencyNS [accessCount]int64 `json:"latency_ns"`
	Values    [accessCount]byte  `json:"values"`
}

func newProbe(content string) (*probe, error) {
	pageSize := os.Getpagesize()
	if len(content) == 0 || len(content) > pageSize {
		return nil, fmt.Errorf("content must be 1 to %d bytes", pageSize)
	}

	// Writing the mapping supplies guest memory backing before the snapshot.
	// mmap supplies the page alignment.
	page, err := syscall.Mmap(-1, 0, pageSize, syscall.PROT_READ|syscall.PROT_WRITE,
		syscall.MAP_PRIVATE|syscall.MAP_ANON)
	if err != nil {
		return nil, fmt.Errorf("map probe page: %w", err)
	}
	for offset := 0; offset < len(page); {
		offset += copy(page[offset:], content)
	}
	if err := syscall.Mprotect(page, syscall.PROT_READ); err != nil {
		_ = syscall.Munmap(page)
		return nil, fmt.Errorf("protect probe page: %w", err)
	}
	return &probe{page: page}, nil
}

// Keep each read inside its timed interval even with compiler optimizations.
//
//go:noinline
func loadByte(addr *byte) byte {
	return *addr
}

func (p *probe) measure() measurement {
	// A concurrent request could touch the page before the first timed read.
	p.mu.Lock()
	defer p.mu.Unlock()

	result := measurement{PageSize: len(p.page)}
	addr := &p.page[0]
	for i := range result.LatencyNS {
		start := time.Now()
		value := loadByte(addr)
		elapsed := time.Since(start)
		result.LatencyNS[i] = elapsed.Nanoseconds()
		result.Values[i] = value
	}
	return result
}

func (p *probe) SayHello(_ context.Context, _ *pb.HelloRequest) (*pb.HelloReply, error) {
	payload, err := json.Marshal(p.measure())
	if err != nil {
		return nil, err
	}
	return &pb.HelloReply{Message: string(payload)}, nil
}

func main() {
	defaultContent, ok := os.LookupEnv("PAGE_CONTENT")
	if !ok {
		defaultContent = "vHive lazy restore probe"
	}
	listenAddr := flag.String("listen", ":50051", "gRPC listen address")
	content := flag.String("content", defaultContent, "text to repeat across the guest page")
	flag.Parse()

	probe, err := newProbe(*content)
	if err != nil {
		log.Fatal(err)
	}

	listener, err := net.Listen("tcp", *listenAddr)
	if err != nil {
		log.Fatal(err)
	}
	server := grpc.NewServer()
	pb.RegisterGreeterServer(server, probe)
	reflection.Register(server)
	log.Printf("listening on %s with a %d-byte probe page", listener.Addr(), len(probe.page))
	if err := server.Serve(listener); err != nil {
		log.Fatal(err)
	}
}
