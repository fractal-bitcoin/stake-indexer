package rdb

import (
	"bufio"
	"context"
	"fmt"
	redis "github.com/go-redis/redis/v8"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestWriterClientsDisableRetries(t *testing.T) {
	path := filepath.Join(t.TempDir(), "redis.yaml")
	if err := os.WriteFile(path, []byte("addrs: [127.0.0.1:1]\n"), 0600); err != nil {
		t.Fatal(err)
	}
	universal, err := Init(path)
	if err != nil {
		t.Fatal(err)
	}
	defer universal.Close()
	if universal.(*redis.Client).Options().MaxRetries != 0 {
		t.Fatal("universal writer retries enabled")
	}
	if err := os.WriteFile(path, []byte("useCluster: true\naddrs: [127.0.0.1:1]\n"), 0600); err != nil {
		t.Fatal(err)
	}
	cluster, err := Init(path)
	if err != nil {
		t.Fatal(err)
	}
	defer cluster.Close()
	options := cluster.(*redis.ClusterClient).Options()
	if options.MaxRetries != -1 || options.MaxRedirects != 0 {
		t.Fatalf("cluster writer retries/redirects enabled: retries=%d redirects=%d", options.MaxRetries, options.MaxRedirects)
	}
}

func TestLostPipelineResponseDoesNotReplayIncrement(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	var mu sync.Mutex
	var balance int64
	connections := 0
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			connections++
			mu.Unlock()
			go func() {
				defer conn.Close()
				r := bufio.NewReader(conn)
				for i := 0; i < 2; i++ {
					cmd, err := readTestCommand(r)
					if err != nil {
						return
					}
					if strings.EqualFold(cmd[0], "incrby") {
						n, _ := strconv.ParseInt(cmd[2], 10, 64)
						mu.Lock()
						balance += n
						mu.Unlock()
					}
				}
				// Both writes executed, but no reply reaches the client.
			}()
		}
	}()
	path := filepath.Join(t.TempDir(), "redis.yaml")
	config := fmt.Sprintf("addrs: [%s]\nreadTimeout: 1s\nwriteTimeout: 1s\n", listener.Addr())
	if err := os.WriteFile(path, []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	client, err := Init(path)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	pipe := client.Pipeline()
	pipe.IncrBy(ctx, "balance", 100)
	pipe.HSet(ctx, "info", "height", 101)
	if _, err := pipe.Exec(ctx); err == nil {
		t.Fatal("lost response must be surfaced to fail-stop caller")
	}
	mu.Lock()
	defer mu.Unlock()
	if balance != 100 || connections != 1 {
		t.Fatalf("increment was replayed: balance=%d connections=%d", balance, connections)
	}
}

func readTestCommand(r *bufio.Reader) ([]string, error) {
	line, err := r.ReadString('\n')
	if err != nil {
		return nil, err
	}
	n, err := strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(line, "*")))
	if err != nil {
		return nil, err
	}
	result := make([]string, n)
	for i := range result {
		line, err = r.ReadString('\n')
		if err != nil {
			return nil, err
		}
		size, err := strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(line, "$")))
		if err != nil {
			return nil, err
		}
		raw := make([]byte, size+2)
		if _, err = io.ReadFull(r, raw); err != nil {
			return nil, err
		}
		result[i] = string(raw[:size])
	}
	return result, nil
}
