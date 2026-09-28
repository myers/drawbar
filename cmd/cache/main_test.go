package main

import (
	"context"
	"net"
	"net/http"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/myers/drawbar/pkg/cache"
	"github.com/myers/drawbar/pkg/config"
)

func TestRun_ServesTokensSignedWithTheSharedKey(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	port := ln.Addr().(*net.TCPAddr).Port
	ln.Close()
	cfg := config.CacheConfig{Enabled: true, Dir: t.TempDir(), AuthDir: t.TempDir(), Port: uint16(port), ServiceName: "127.0.0.1"}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- run(ctx, cfg) }()

	// The controller writes the key after the cache is already waiting.
	time.Sleep(100 * time.Millisecond)
	key, err := cache.LoadOrCreateKey(cfg.KeyFile())
	require.NoError(t, err)
	url, _ := cache.NewIssuer(key, "http://127.0.0.1:"+strconv.Itoa(port), time.Hour, cfg.RevokeDir()).
		RegisterJob(cache.NewScope("org/a", "refs/heads/main", "", ""))

	require.Eventually(t, func() bool {
		resp, err := http.Get(url + "_apis/artifactcache/cache?keys=k&version=v1")
		if err != nil {
			return false
		}
		resp.Body.Close()
		return resp.StatusCode == http.StatusNoContent
	}, 5*time.Second, 50*time.Millisecond)

	cancel()
	assert.NoError(t, <-done)
}

func TestRun_RefusesDisabledCache(t *testing.T) {
	assert.Error(t, run(context.Background(), config.CacheConfig{}))
}
