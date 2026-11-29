// Copyright (c) 2026 Stellar Index contributors.
// SPDX-License-Identifier: Apache-2.0

package auth

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"

	"github.com/Stellar-Index/StellarIndex/internal/cachekeys"
)

var errScanFault = errors.New("scan fault")

// twoPageScan splits miniredis's single-page SCAN reply into two pages, and fails the second when fail is set.
type twoPageScan struct {
	fail error
	rest []string
}

func (f *twoPageScan) DialHook(next redis.DialHook) redis.DialHook {
	return func(ctx context.Context, network, addr string) (net.Conn, error) { return next(ctx, network, addr) }
}

func (f *twoPageScan) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		sc, ok := cmd.(*redis.ScanCmd)
		if !ok || !strings.EqualFold(cmd.Name(), "scan") {
			return next(ctx, cmd)
		}
		if f.rest == nil {
			if err := next(ctx, cmd); err != nil {
				return err
			}
			keys, _ := sc.Val()
			half := len(keys) / 2
			f.rest = append([]string{}, keys[half:]...)
			sc.SetVal(keys[:half], 1)
			return nil
		}
		if f.fail != nil {
			sc.SetErr(f.fail)
			return f.fail
		}
		sc.SetVal(f.rest, 0)
		return nil
	}
}

func (f *twoPageScan) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return next
}

func seedWalkRecords(t *testing.T, mr *miniredis.Miniredis, n int) {
	t.Helper()
	for i := range n {
		body := fmt.Sprintf(`{"key_id":"kid_%d","identifier":"account:a","tier":"apikey"}`, i)
		if err := mr.Set(cachekeys.APIKey(fmt.Sprintf("%064d", i)).String(), body); err != nil {
			t.Fatal(err)
		}
	}
}

func TestWalkAPIKeyRecords_VisitsEveryRecordAcrossPages(t *testing.T) {
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })
	rdb.AddHook(&twoPageScan{})
	const n = 2500
	seedWalkRecords(t, mr, n)

	seen := map[string]bool{}
	err := NewRedisAPIKeyStore(rdb).walkAPIKeyRecords(context.Background(), func(hash string, _ APIKeyRecord) (bool, error) {
		seen[hash] = true
		return false, nil
	})
	if err != nil || len(seen) != n {
		t.Fatalf("visited %d of %d records, err %v", len(seen), n, err)
	}
}

func TestWalkAPIKeyRecords_ScanErrorBetweenPagesIsReturned(t *testing.T) {
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })
	rdb.AddHook(&twoPageScan{fail: errScanFault})
	seedWalkRecords(t, mr, 2500)

	visited := 0
	err := NewRedisAPIKeyStore(rdb).walkAPIKeyRecords(context.Background(), func(string, APIKeyRecord) (bool, error) {
		visited++
		return false, nil
	})
	if !errors.Is(err, errScanFault) {
		t.Fatalf("err = %v, want the scan fault (visited %d)", err, visited)
	}
}

func TestWalkAPIKeyRecords_CancelledContextIsAnError(t *testing.T) {
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })
	seedWalkRecords(t, mr, 10)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	err := NewRedisAPIKeyStore(rdb).walkAPIKeyRecords(ctx, func(string, APIKeyRecord) (bool, error) { return false, nil })
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
}
