// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package main

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/linuxfoundation/lfx-v2-fga-sync/pkg/constants"
	"github.com/nats-io/nats.go/jetstream"
	openfga "github.com/openfga/go-sdk"
	"github.com/openfga/go-sdk/client"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// cacheKeyGolden mirrors testdata/cache_key_golden.json, which is shared byte
// for byte with lfx-v2-indexer-service.
type cacheKeyGolden struct {
	InvalidationKey string `json:"invalidation_key"`
	ModelID         string `json:"model_id"`
	Cases           []struct {
		Name string `json:"name"`
		// ModelID overrides the top-level model ID for this case.
		ModelID  string `json:"model_id"`
		Object   string `json:"object"`
		Relation string `json:"relation"`
		User     string `json:"user"`
		Want     string `json:"want"`
	} `json:"cases"`
}

// keyRecordingKV records every key passed to Get and Put.
type keyRecordingKV struct {
	mu   sync.Mutex
	gets []string
	puts []string
}

func (k *keyRecordingKV) Get(_ context.Context, key string) (jetstream.KeyValueEntry, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.gets = append(k.gets, key)
	return nil, jetstream.ErrKeyNotFound
}

func (k *keyRecordingKV) Put(_ context.Context, key string, _ []byte) (uint64, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.puts = append(k.puts, key)
	return 1, nil
}

func (k *keyRecordingKV) Create(
	_ context.Context, key string, _ []byte, _ ...jetstream.KVCreateOpt,
) (uint64, error) {
	return k.Put(context.Background(), key, nil)
}

func (k *keyRecordingKV) Update(_ context.Context, key string, _ []byte, _ uint64) (uint64, error) {
	return k.Put(context.Background(), key, nil)
}

func (k *keyRecordingKV) PutString(_ context.Context, key, _ string) (uint64, error) {
	return k.Put(context.Background(), key, nil)
}

func (k *keyRecordingKV) Delete(context.Context, string, ...jetstream.KVDeleteOpt) error {
	return nil
}

func loadCacheKeyGolden(t *testing.T) cacheKeyGolden {
	t.Helper()
	raw, err := os.ReadFile("testdata/cache_key_golden.json")
	require.NoError(t, err)
	var golden cacheKeyGolden
	require.NoError(t, json.Unmarshal(raw, &golden))
	require.NotEmpty(t, golden.Cases)
	return golden
}

func TestCacheKeyMatchesGolden(t *testing.T) {
	golden := loadCacheKeyGolden(t)

	for _, tc := range golden.Cases {
		t.Run(tc.Name, func(t *testing.T) {
			modelID := golden.ModelID
			if tc.ModelID != "" {
				modelID = tc.ModelID
			}
			got := cacheKey(modelID, tc.Object+"#"+tc.Relation+"@"+tc.User)
			assert.Equal(t, tc.Want, got)

			kv := &keyRecordingKV{}
			cache := CacheLayer{bucket: kv, modelID: modelID}
			tuple := client.ClientBatchCheckItem{Object: tc.Object, Relation: tc.Relation, User: tc.User}

			cache.lookupEntry(context.Background(), tuple, invalidationCutoff{})
			assert.Equal(t, []string{tc.Want}, kv.gets, "lookupEntry read key")

			result := map[string]openfga.BatchCheckSingleResult{"1": {Allowed: openfga.PtrBool(true)}}
			cache.buildResponseAndWriteBack(context.Background(), nil, result,
				map[string]client.ClientBatchCheckItem{"1": tuple}, invalidationCutoffs{}, false)
			assert.Equal(t, []string{tc.Want}, kv.puts, "buildResponseAndWriteBack write key")
		})
	}
}

// TestCacheKeyBoundForLongestAcceptedLine tests that every key read or written
// for an accepted check line stays under half of the NATS server's default
// 4096-byte control-line limit, even for a direct get, whose subject carries
// the key.
func TestCacheKeyBoundForLongestAcceptedLine(t *testing.T) {
	const maxKeyBytes = 1670 // "rel.", a 26-byte model ID, ".", then base32 (no padding) of maxRelationKeyBytes
	directGetPrefix := "$JS.API.DIRECT.GET.KV_" + constants.KVBucketNameSyncCache + "."

	lines := map[string]string{
		"longest ASCII line": "project:" + strings.Repeat("a", 248) + "#" + strings.Repeat("r", 50) +
			"@user:" + strings.Repeat("u", 507),
		"1024-byte line of multi-byte characters": "project:" + strings.Repeat("a", 248) + "#viewers@user:" +
			strings.Repeat("é", 377),
	}

	fgaService := newFgaService(&MockFgaClient{}, nil, false)
	for name, l := range lines {
		t.Run(name, func(t *testing.T) {
			req, err := fgaService.parseCheckRequest([]byte(l))
			require.NoError(t, err, "line must be accepted")

			kv := &keyRecordingKV{}
			cache := CacheLayer{bucket: kv, modelID: testModelA}
			tuple := client.ClientBatchCheckItem{Object: req.Object, Relation: req.Relation, User: req.User}
			cache.lookupEntry(context.Background(), tuple, invalidationCutoff{})
			result := map[string]openfga.BatchCheckSingleResult{"1": {Allowed: openfga.PtrBool(true)}}
			cache.buildResponseAndWriteBack(context.Background(), nil, result,
				map[string]client.ClientBatchCheckItem{"1": tuple}, invalidationCutoffs{}, false)

			require.Len(t, kv.puts, 1, "the entry is written back")
			for _, key := range append(kv.gets, kv.puts...) {
				assert.LessOrEqual(t, len(key), maxKeyBytes)
				assert.Less(t, len(directGetPrefix+key), 4096/2)
			}
		})
	}
}

func TestInvalidationKeyMatchesGolden(t *testing.T) {
	golden := loadCacheKeyGolden(t)

	kv := &keyRecordingKV{}
	require.NoError(t, CacheLayer{bucket: kv}.invalidate(context.Background(), globalReasonModeGlobal))
	assert.Equal(t, []string{golden.InvalidationKey}, kv.puts)

	_, err := CacheLayer{bucket: kv}.getLastInvalidation(context.Background())
	require.NoError(t, err)
	assert.Equal(t, []string{golden.InvalidationKey}, kv.gets)
}
