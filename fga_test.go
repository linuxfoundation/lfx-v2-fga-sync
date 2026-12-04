// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

// Package main provides the fga-sync service entry point and supporting types.
package main

import (
	"context"
	"encoding/base32"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/linuxfoundation/lfx-v2-fga-sync/pkg/constants"
	"github.com/nats-io/nats.go/jetstream"
	openfga "github.com/openfga/go-sdk"
	. "github.com/openfga/go-sdk/client"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// MockNatsKeyValue is a mock implementation of INatsKeyValue for testing
type MockNatsKeyValue struct {
	mock.Mock
}

func (m *MockNatsKeyValue) Get(ctx context.Context, key string) (jetstream.KeyValueEntry, error) {
	args := m.Called(ctx, key)
	if args.Get(0) == nil {
		return nil, args.Error(1)
	}
	return args.Get(0).(jetstream.KeyValueEntry), args.Error(1)
}

func (m *MockNatsKeyValue) Put(ctx context.Context, key string, value []byte) (uint64, error) {
	args := m.Called(ctx, key, value)
	return args.Get(0).(uint64), args.Error(1)
}

func (m *MockNatsKeyValue) Create(
	ctx context.Context, key string, value []byte, _ ...jetstream.KVCreateOpt,
) (uint64, error) {
	args := m.Called(ctx, key, value)
	return args.Get(0).(uint64), args.Error(1)
}

func (m *MockNatsKeyValue) Update(ctx context.Context, key string, value []byte, revision uint64) (uint64, error) {
	args := m.Called(ctx, key, value, revision)
	return args.Get(0).(uint64), args.Error(1)
}

func (m *MockNatsKeyValue) PutString(ctx context.Context, key string, value string) (uint64, error) {
	args := m.Called(ctx, key, value)
	return args.Get(0).(uint64), args.Error(1)
}

func (m *MockNatsKeyValue) Delete(ctx context.Context, key string, _ ...jetstream.KVDeleteOpt) error {
	return m.Called(ctx, key).Error(0)
}

// TestCacheKeyEncoding tests the cache key encoding functionality
func TestCacheKeyEncoding(t *testing.T) {
	tests := []struct {
		name        string
		relationKey string
		wantPrefix  string
	}{
		{
			name:        "simple relation",
			relationKey: "project:123#writer@user:456",
			wantPrefix:  "rel.",
		},
		{
			name:        "complex relation",
			relationKey: "org:linux-foundation/project:kernel#maintainer@user:torvalds",
			wantPrefix:  "rel.",
		},
		{
			name:        "wildcard user",
			relationKey: "project:public#viewer@user:*",
			wantPrefix:  "rel.",
		},
		{
			name:        "group relation",
			relationKey: "project:123#writer@group:developers",
			wantPrefix:  "rel.",
		},
	}

	// Use the same encoder as in the actual code
	encoder := base32.StdEncoding.WithPadding(base32.NoPadding)

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Encode the relation key
			encoded := encoder.EncodeToString([]byte(tt.relationKey))
			cacheKey := tt.wantPrefix + encoded

			// Verify it starts with the correct prefix
			if !strings.HasPrefix(cacheKey, tt.wantPrefix) {
				t.Errorf("cache key should start with %s, got %s", tt.wantPrefix, cacheKey)
			}

			// Verify we can decode it back
			withoutPrefix := strings.TrimPrefix(cacheKey, tt.wantPrefix)
			decoded, err := encoder.DecodeString(withoutPrefix)
			if err != nil {
				t.Errorf("failed to decode cache key: %v", err)
			}
			if string(decoded) != tt.relationKey {
				t.Errorf("decoded key mismatch: got %s, want %s", decoded, tt.relationKey)
			}
		})
	}
}

// TestExtractCheckRequests tests the parsing of check requests
func TestExtractCheckRequests(t *testing.T) {
	tests := []struct {
		name          string
		payload       []byte
		expectError   bool
		expectedCount int
		description   string
	}{
		{
			name:          "single valid request",
			payload:       []byte("project:123#writer@user:456"),
			expectError:   false,
			expectedCount: 1,
			description:   "should parse single check request",
		},
		{
			name:          "multiple valid requests",
			payload:       []byte("project:123#writer@user:456\nproject:789#viewer@user:456"),
			expectError:   false,
			expectedCount: 2,
			description:   "should parse multiple check requests separated by newlines",
		},
		{
			name:          "empty lines ignored",
			payload:       []byte("project:123#writer@user:456\n\nproject:789#viewer@user:456\n"),
			expectError:   false,
			expectedCount: 2,
			description:   "should ignore empty lines",
		},
		{
			name:          "invalid format - missing @",
			payload:       []byte("project:123#writeruser:456"),
			expectError:   true,
			expectedCount: 0,
			description:   "should error on missing @ separator",
		},
		{
			name:          "invalid format - missing #",
			payload:       []byte("project:123writer@user:456"),
			expectError:   true,
			expectedCount: 0,
			description:   "should error on missing # separator",
		},
		{
			name:          "empty payload",
			payload:       []byte(""),
			expectError:   false,
			expectedCount: 0,
			description:   "should handle empty payload",
		},
		{
			name:          "only newlines",
			payload:       []byte("\n\n\n"),
			expectError:   false,
			expectedCount: 0,
			description:   "should handle payload with only newlines",
		},
	}

	fgaService := newFgaService(&MockFgaClient{}, nil, false)

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			requests, err := fgaService.ExtractCheckRequests(tt.payload)

			if tt.expectError && err == nil {
				t.Errorf("expected error but got none")
			}
			if !tt.expectError && err != nil {
				t.Errorf("unexpected error: %v", err)
			}
			if len(requests) != tt.expectedCount {
				t.Errorf("expected %d requests, got %d", tt.expectedCount, len(requests))
			}

			t.Logf("%s: %s", tt.name, tt.description)
		})
	}
}

// TestParseCheckRequestLimits tests that parseCheckRequest applies OpenFGA's
// CheckRequestTupleKey limits, counted in characters, and the line byte limit.
func TestParseCheckRequestLimits(t *testing.T) {
	line := func(object, relation, user string) string {
		return object + "#" + relation + "@" + user
	}
	pad := func(prefix string, r rune, chars int) string {
		return prefix + strings.Repeat(string(r), chars-len([]rune(prefix)))
	}

	tests := []struct {
		name    string
		line    string
		wantErr bool
	}{
		{name: "object at 256 characters", line: line(pad("project:", 'a', 256), "viewer", "user:u1")},
		{name: "object at 257 characters", line: line(pad("project:", 'a', 257), "viewer", "user:u1"), wantErr: true},
		{name: "object of multi-byte characters at 256", line: line(pad("project:", 'é', 256), "viewer", "user:u1")},
		{name: "object of multi-byte characters at 257", line: line(pad("project:", 'é', 257), "viewer", "user:u1"), wantErr: true},
		{name: "object at 2 characters", line: line("pj", "viewer", "user:u1")},
		{name: "object of 1 character", line: line("p", "viewer", "user:u1"), wantErr: true},
		{name: "relation at 50 characters", line: line("project:p1", strings.Repeat("r", 50), "user:u1")},
		{name: "relation at 51 characters", line: line("project:p1", strings.Repeat("r", 51), "user:u1"), wantErr: true},
		{name: "relation of multi-byte characters at 50", line: line("project:p1", strings.Repeat("é", 50), "user:u1")},
		{name: "relation of multi-byte characters at 51", line: line("project:p1", strings.Repeat("é", 51), "user:u1"), wantErr: true},
		{name: "empty relation", line: line("project:p1", "", "user:u1"), wantErr: true},
		{name: "relation containing a colon", line: line("project:p1", "view:er", "user:u1"), wantErr: true},
		{name: "relation containing a hash", line: line("project:p1", "view#er", "user:u1"), wantErr: true},
		{name: "user at 512 characters", line: line("project:p1", "viewer", pad("user:", 'u', 512))},
		{name: "user at 513 characters", line: line("project:p1", "viewer", pad("user:", 'u', 513)), wantErr: true},
		{name: "user of 512 multi-byte characters is over the line byte limit", line: line("project:p1", "viewer", pad("user:", 'é', 512)), wantErr: true},
		{name: "user of multi-byte characters within the line byte limit", line: line("project:p1", "viewer", pad("user:", 'é', 400))},
		{name: "user of 1 character", line: line("project:p1", "viewer", "u"), wantErr: true},
		{name: "user containing @ is kept whole", line: line("project:p1", "viewer", "user:a@b")},
		// 256 + 1 + 7 + 1 + 5 + 377*2 = 1024 bytes; every field is within its character limit.
		{name: "line of exactly 1024 bytes", line: line(pad("project:", 'a', 256), "viewers", "user:"+strings.Repeat("é", 377))},
		// 256 + 1 + 6 + 1 + 5 + 378*2 = 1025 bytes.
		{name: "line of 1025 bytes", line: line(pad("project:", 'a', 256), "viewer", "user:"+strings.Repeat("é", 378)), wantErr: true},
		{
			name:    "4-byte characters within every field limit but over 1024 bytes",
			line:    line(pad("project:", '😀', 256), strings.Repeat("😀", 50), pad("user:", '😀', 512)),
			wantErr: true,
		},
		{name: "space in object", line: line("project:p 1", "viewer", "user:u1"), wantErr: true},
		{name: "tab in relation", line: line("project:p1", "viewer\tx", "user:u1"), wantErr: true},
		{name: "form feed in user", line: line("project:p1", "viewer", "user:u\f1"), wantErr: true},
		{name: "carriage return in user", line: line("project:p1", "viewer", "user:u1\r"), wantErr: true},
		{name: "vertical tab in object is accepted, as OpenFGA does", line: line("project:p\v1", "viewer", "user:u1")},
		{name: "no-break space in user is accepted, as OpenFGA does", line: line("project:p1", "viewer", "user:u\u00a01")},
	}

	fgaService := newFgaService(&MockFgaClient{}, nil, false)

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := fgaService.parseCheckRequest([]byte(tt.line))
			if tt.wantErr {
				assert.Error(t, err)
				if err != nil {
					assert.NotContains(t, err.Error(), tt.line, "error must not echo the line")
				}
				return
			}
			assert.NoError(t, err)
		})
	}
}

// TestParseCheckRequestErrorsDoNotEchoLine tests that format errors do not
// include the rejected line.
func TestParseCheckRequestErrorsDoNotEchoLine(t *testing.T) {
	fgaService := newFgaService(&MockFgaClient{}, nil, false)
	for _, l := range []string{"project:p1-viewer-user:u1", "project:p1viewer@user:u1"} {
		_, err := fgaService.parseCheckRequest([]byte(l))
		if assert.Error(t, err) {
			assert.NotContains(t, err.Error(), l)
		}
	}
}

// TestReadObjectTuples tests the ReadObjectTuples function
func TestReadObjectTuples(t *testing.T) {
	tests := []struct {
		name           string
		object         string
		mockSetup      func(*MockFgaClient)
		expectedTuples []openfga.Tuple
		expectError    bool
		description    string
	}{
		{
			name:   "single page of tuples",
			object: "project:123",
			mockSetup: func(m *MockFgaClient) {
				m.On("Read", mock.Anything, mock.MatchedBy(func(req ClientReadRequest) bool {
					return req.Object != nil && *req.Object == "project:123"
				}), mock.Anything).Return(&ClientReadResponse{
					Tuples: []openfga.Tuple{
						{Key: openfga.TupleKey{User: "user:456", Relation: "writer", Object: "project:123"}},
						{Key: openfga.TupleKey{User: "user:789", Relation: "viewer", Object: "project:123"}},
					},
					ContinuationToken: "",
				}, nil).Once()
			},
			expectedTuples: []openfga.Tuple{
				{Key: openfga.TupleKey{User: "user:456", Relation: "writer", Object: "project:123"}},
				{Key: openfga.TupleKey{User: "user:789", Relation: "viewer", Object: "project:123"}},
			},
			expectError: false,
			description: "should return all tuples from single page",
		},
		{
			name:   "multiple pages with pagination",
			object: "project:456",
			mockSetup: func(m *MockFgaClient) {
				// First page
				m.On("Read", mock.Anything, mock.MatchedBy(func(req ClientReadRequest) bool {
					return req.Object != nil && *req.Object == "project:456"
				}), mock.MatchedBy(func(opts ClientReadOptions) bool {
					return opts.ContinuationToken == nil
				})).Return(&ClientReadResponse{
					Tuples: []openfga.Tuple{
						{Key: openfga.TupleKey{User: "user:111", Relation: "writer", Object: "project:456"}},
						{Key: openfga.TupleKey{User: "user:222", Relation: "writer", Object: "project:456"}},
					},
					ContinuationToken: "page-2-token",
				}, nil).Once()

				// Second page
				m.On("Read", mock.Anything, mock.MatchedBy(func(req ClientReadRequest) bool {
					return req.Object != nil && *req.Object == "project:456"
				}), mock.MatchedBy(func(opts ClientReadOptions) bool {
					return opts.ContinuationToken != nil && *opts.ContinuationToken == "page-2-token"
				})).Return(&ClientReadResponse{
					Tuples: []openfga.Tuple{
						{Key: openfga.TupleKey{User: "user:333", Relation: "viewer", Object: "project:456"}},
						{Key: openfga.TupleKey{User: "group:devs", Relation: "writer", Object: "project:456"}},
					},
					ContinuationToken: "",
				}, nil).Once()
			},
			expectedTuples: []openfga.Tuple{
				{Key: openfga.TupleKey{User: "user:111", Relation: "writer", Object: "project:456"}},
				{Key: openfga.TupleKey{User: "user:222", Relation: "writer", Object: "project:456"}},
				{Key: openfga.TupleKey{User: "user:333", Relation: "viewer", Object: "project:456"}},
				{Key: openfga.TupleKey{User: "group:devs", Relation: "writer", Object: "project:456"}},
			},
			expectError: false,
			description: "should aggregate tuples from multiple pages",
		},
		{
			name:   "empty result",
			object: "project:789",
			mockSetup: func(m *MockFgaClient) {
				m.On("Read", mock.Anything, mock.MatchedBy(func(req ClientReadRequest) bool {
					return req.Object != nil && *req.Object == "project:789"
				}), mock.Anything).Return(&ClientReadResponse{
					Tuples:            []openfga.Tuple{},
					ContinuationToken: "",
				}, nil).Once()
			},
			expectedTuples: []openfga.Tuple{},
			expectError:    false,
			description:    "should handle empty result",
		},
		{
			name:   "error on first page",
			object: "project:error",
			mockSetup: func(m *MockFgaClient) {
				m.On("Read", mock.Anything, mock.MatchedBy(func(req ClientReadRequest) bool {
					return req.Object != nil && *req.Object == "project:error"
				}), mock.Anything).Return((*ClientReadResponse)(nil), errors.New("fga read error")).Once()
			},
			expectedTuples: nil,
			expectError:    true,
			description:    "should return error on read failure",
		},
		{
			name:   "error on subsequent page",
			object: "project:partial",
			mockSetup: func(m *MockFgaClient) {
				// First page succeeds
				m.On("Read", mock.Anything, mock.MatchedBy(func(req ClientReadRequest) bool {
					return req.Object != nil && *req.Object == "project:partial"
				}), mock.MatchedBy(func(opts ClientReadOptions) bool {
					return opts.ContinuationToken == nil
				})).Return(&ClientReadResponse{
					Tuples: []openfga.Tuple{
						{Key: openfga.TupleKey{User: "user:100", Relation: "writer", Object: "project:partial"}},
					},
					ContinuationToken: "error-token",
				}, nil).Once()

				// Second page fails
				m.On("Read", mock.Anything, mock.MatchedBy(func(req ClientReadRequest) bool {
					return req.Object != nil && *req.Object == "project:partial"
				}), mock.MatchedBy(func(opts ClientReadOptions) bool {
					return opts.ContinuationToken != nil && *opts.ContinuationToken == "error-token"
				})).Return((*ClientReadResponse)(nil), errors.New("pagination error")).Once()
			},
			expectedTuples: nil,
			expectError:    true,
			description:    "should return error on pagination failure",
		},
		{
			name:   "wildcard and group users",
			object: "project:public",
			mockSetup: func(m *MockFgaClient) {
				m.On("Read", mock.Anything, mock.MatchedBy(func(req ClientReadRequest) bool {
					return req.Object != nil && *req.Object == "project:public"
				}), mock.Anything).Return(&ClientReadResponse{
					Tuples: []openfga.Tuple{
						{Key: openfga.TupleKey{User: "user:*", Relation: "viewer", Object: "project:public"}},
						{Key: openfga.TupleKey{User: "group:writers", Relation: "writer", Object: "project:public"}},
						{Key: openfga.TupleKey{User: "user:123", Relation: "writer", Object: "project:public"}},
					},
					ContinuationToken: "",
				}, nil).Once()
			},
			expectedTuples: []openfga.Tuple{
				{Key: openfga.TupleKey{User: "user:*", Relation: "viewer", Object: "project:public"}},
				{Key: openfga.TupleKey{User: "group:writers", Relation: "writer", Object: "project:public"}},
				{Key: openfga.TupleKey{User: "user:123", Relation: "writer", Object: "project:public"}},
			},
			expectError: false,
			description: "should handle wildcard and group users",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Create mock client and service
			mockClient := new(MockFgaClient)
			tt.mockSetup(mockClient)

			store := TupleStore{client: mockClient}

			// Execute the function
			ctx := context.Background()
			tuples, err := store.ReadObjectTuples(ctx, tt.object)

			// Verify error expectations
			if tt.expectError && err == nil {
				t.Errorf("%s: expected error but got none", tt.description)
			}
			if !tt.expectError && err != nil {
				t.Errorf("%s: unexpected error: %v", tt.description, err)
			}

			// Verify tuple results
			if !tt.expectError {
				if len(tuples) != len(tt.expectedTuples) {
					t.Errorf("%s: expected %d tuples, got %d", tt.description, len(tt.expectedTuples), len(tuples))
				}
				for i, tuple := range tuples {
					if i >= len(tt.expectedTuples) {
						break
					}
					expected := tt.expectedTuples[i]
					if tuple.Key.User != expected.Key.User ||
						tuple.Key.Relation != expected.Key.Relation ||
						tuple.Key.Object != expected.Key.Object {
						t.Errorf("%s: tuple %d mismatch: got %+v, want %+v",
							tt.description, i, tuple.Key, expected.Key)
					}
				}
			}

			// Verify all expectations were met
			mockClient.AssertExpectations(t)
		})
	}
}

// TestSyncObjectTuples_RelationMapping tests the relation mapping logic
func TestSyncObjectTuples_RelationMapping(t *testing.T) {
	tests := []struct {
		name          string
		object        string
		relations     []ClientTupleKey
		expectedCount int
		description   string
	}{
		{
			name:   "relations with object field empty",
			object: "project:123",
			relations: []ClientTupleKey{
				{User: "user:456", Relation: "writer", Object: ""},
				{User: "user:789", Relation: "viewer", Object: ""},
			},
			expectedCount: 2,
			description:   "should fill in empty object fields",
		},
		{
			name:   "relations with matching object",
			object: "project:123",
			relations: []ClientTupleKey{
				{User: "user:456", Relation: "writer", Object: "project:123"},
				{User: "user:789", Relation: "viewer", Object: "project:123"},
			},
			expectedCount: 2,
			description:   "should accept matching object fields",
		},
		{
			name:   "relations with different object",
			object: "project:123",
			relations: []ClientTupleKey{
				{User: "user:456", Relation: "writer", Object: "project:999"},
				{User: "user:789", Relation: "viewer", Object: "project:123"},
			},
			expectedCount: 1,
			description:   "should skip relations with different objects",
		},
		{
			name:          "empty relations",
			object:        "project:123",
			relations:     []ClientTupleKey{},
			expectedCount: 0,
			description:   "should handle empty relations",
		},
		{
			name:          "nil relations",
			object:        "project:123",
			relations:     nil,
			expectedCount: 0,
			description:   "should handle nil relations",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Create a map to simulate the function's behavior
			relationsMap := make(map[string]ClientTupleKey)
			for _, relation := range tt.relations {
				switch {
				case relation.Object == "":
					relation.Object = tt.object
				case relation.Object != tt.object:
					// Skip relations for different objects
					continue
				}
				key := relation.User + "#" + relation.Relation
				relationsMap[key] = relation
			}

			if len(relationsMap) != tt.expectedCount {
				t.Errorf("%s: expected %d relations in map, got %d",
					tt.description, tt.expectedCount, len(relationsMap))
			}
		})
	}
}

// TestCacheKeyGeneration tests the cache key generation for relations
func TestCacheKeyGeneration(t *testing.T) {
	encoder := base32.StdEncoding.WithPadding(base32.NoPadding)

	tests := []struct {
		name    string
		tuple   ClientBatchCheckItem
		wantKey string
	}{
		{
			name: "standard tuple",
			tuple: ClientBatchCheckItem{
				User:     "user:123",
				Relation: "writer",
				Object:   "project:456",
			},
			wantKey: "rel." + testModelA + "." + encoder.EncodeToString([]byte("project:456#writer@user:123")),
		},
		{
			name: "wildcard user",
			tuple: ClientBatchCheckItem{
				User:     "user:*",
				Relation: "viewer",
				Object:   "project:public",
			},
			wantKey: "rel." + testModelA + "." + encoder.EncodeToString([]byte("project:public#viewer@user:*")),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			relationKey := tt.tuple.Object + "#" + tt.tuple.Relation + "@" + tt.tuple.User
			got := cacheKey(testModelA, relationKey)

			if got != tt.wantKey {
				t.Errorf("cache key mismatch: got %s, want %s", got, tt.wantKey)
			}
		})
	}
}

// TestResponseMessageBuilding tests the response message building logic
func TestResponseMessageBuilding(t *testing.T) {
	tests := []struct {
		name            string
		tupleCount      int
		expectedMinSize int
		description     string
	}{
		{
			name:            "small batch",
			tupleCount:      5,
			expectedMinSize: 5 * 80, // 80 bytes per tuple estimate
			description:     "should preallocate for small batch",
		},
		{
			name:            "large batch",
			tupleCount:      100,
			expectedMinSize: 100 * 80,
			description:     "should preallocate for large batch",
		},
		{
			name:            "empty batch",
			tupleCount:      0,
			expectedMinSize: 0,
			description:     "should handle empty batch",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Simulate the message preallocation
			message := make([]byte, 0, 80*tt.tupleCount)

			if cap(message) != tt.expectedMinSize {
				t.Errorf("%s: expected capacity %d, got %d",
					tt.description, tt.expectedMinSize, cap(message))
			}
		})
	}
}

// TestCacheInvalidationLogic tests the cache invalidation timestamp logic
func TestCacheInvalidationLogic(t *testing.T) {
	tests := []struct {
		name               string
		setupCache         func(*MockKeyValue)
		expectInvalidation bool
		description        string
	}{
		{
			name: "no invalidation key",
			setupCache: func(m *MockKeyValue) {
				m.SetNotFound("inv")
			},
			expectInvalidation: false,
			description:        "should handle missing invalidation key",
		},
		{
			name: "invalidation key exists",
			setupCache: func(m *MockKeyValue) {
				m.data["inv"] = []byte("1")
				m.createdTimes["inv"] = time.Now().Add(-5 * time.Minute)
			},
			expectInvalidation: true,
			description:        "should read invalidation timestamp",
		},
		{
			name: "cache error",
			setupCache: func(m *MockKeyValue) {
				m.SetError(errors.New("cache error"))
			},
			expectInvalidation: false,
			description:        "should handle cache errors",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockCache := NewMockKeyValue()
			tt.setupCache(mockCache)

			// Test the invalidation logic
			ctx := context.Background()
			entry, err := mockCache.Get(ctx, "inv")

			if tt.expectInvalidation {
				if err != nil {
					t.Errorf("%s: unexpected error: %v", tt.description, err)
				}
				if entry == nil {
					t.Errorf("%s: expected entry, got nil", tt.description)
				}
			} else if err == nil && entry != nil {
				t.Errorf("%s: expected no entry or error, got entry", tt.description)
			}
		})
	}
}

// TestGetTuplesByRelation tests the GetTuplesByRelation function
func TestGetTuplesByRelation(t *testing.T) {
	tests := []struct {
		name           string
		object         string
		relation       string
		mockSetup      func(*MockFgaClient)
		expectedTuples []openfga.Tuple
		expectError    bool
		description    string
	}{
		{
			name:     "filter by meeting_coordinator relation",
			object:   "project:123",
			relation: "meeting_coordinator",
			mockSetup: func(m *MockFgaClient) {
				m.On("Read", mock.Anything, mock.MatchedBy(func(req ClientReadRequest) bool {
					return req.Object != nil && *req.Object == "project:123"
				}), mock.Anything).Return(&ClientReadResponse{
					Tuples: []openfga.Tuple{
						{Key: openfga.TupleKey{User: "user:organizer1", Relation: "meeting_coordinator", Object: "project:123"}},
						{Key: openfga.TupleKey{User: "user:writer1", Relation: "writer", Object: "project:123"}},
						{Key: openfga.TupleKey{User: "user:organizer2", Relation: "meeting_coordinator", Object: "project:123"}},
						{Key: openfga.TupleKey{User: "user:viewer1", Relation: "viewer", Object: "project:123"}},
					},
					ContinuationToken: "",
				}, nil).Once()
			},
			expectedTuples: []openfga.Tuple{
				{Key: openfga.TupleKey{User: "user:organizer1", Relation: "meeting_coordinator", Object: "project:123"}},
				{Key: openfga.TupleKey{User: "user:organizer2", Relation: "meeting_coordinator", Object: "project:123"}},
			},
			expectError: false,
			description: "should return only meeting_coordinator tuples",
		},
		{
			name:     "filter by writer relation",
			object:   "project:456",
			relation: "writer",
			mockSetup: func(m *MockFgaClient) {
				m.On("Read", mock.Anything, mock.MatchedBy(func(req ClientReadRequest) bool {
					return req.Object != nil && *req.Object == "project:456"
				}), mock.Anything).Return(&ClientReadResponse{
					Tuples: []openfga.Tuple{
						{Key: openfga.TupleKey{User: "user:organizer1", Relation: "meeting_coordinator", Object: "project:456"}},
						{Key: openfga.TupleKey{User: "user:writer1", Relation: "writer", Object: "project:456"}},
						{Key: openfga.TupleKey{User: "user:writer2", Relation: "writer", Object: "project:456"}},
					},
					ContinuationToken: "",
				}, nil).Once()
			},
			expectedTuples: []openfga.Tuple{
				{Key: openfga.TupleKey{User: "user:writer1", Relation: "writer", Object: "project:456"}},
				{Key: openfga.TupleKey{User: "user:writer2", Relation: "writer", Object: "project:456"}},
			},
			expectError: false,
			description: "should return only writer tuples",
		},
		{
			name:     "no matching relation",
			object:   "project:789",
			relation: "nonexistent",
			mockSetup: func(m *MockFgaClient) {
				m.On("Read", mock.Anything, mock.MatchedBy(func(req ClientReadRequest) bool {
					return req.Object != nil && *req.Object == "project:789"
				}), mock.Anything).Return(&ClientReadResponse{
					Tuples: []openfga.Tuple{
						{Key: openfga.TupleKey{User: "user:writer1", Relation: "writer", Object: "project:789"}},
						{Key: openfga.TupleKey{User: "user:viewer1", Relation: "viewer", Object: "project:789"}},
					},
					ContinuationToken: "",
				}, nil).Once()
			},
			expectedTuples: []openfga.Tuple{},
			expectError:    false,
			description:    "should return empty slice when no tuples match relation",
		},
		{
			name:     "empty tuples from object",
			object:   "project:empty",
			relation: "writer",
			mockSetup: func(m *MockFgaClient) {
				m.On("Read", mock.Anything, mock.MatchedBy(func(req ClientReadRequest) bool {
					return req.Object != nil && *req.Object == "project:empty"
				}), mock.Anything).Return(&ClientReadResponse{
					Tuples:            []openfga.Tuple{},
					ContinuationToken: "",
				}, nil).Once()
			},
			expectedTuples: []openfga.Tuple{},
			expectError:    false,
			description:    "should return empty slice when object has no tuples",
		},
		{
			name:     "read error from OpenFGA",
			object:   "project:error",
			relation: "writer",
			mockSetup: func(m *MockFgaClient) {
				m.On("Read", mock.Anything, mock.MatchedBy(func(req ClientReadRequest) bool {
					return req.Object != nil && *req.Object == "project:error"
				}), mock.Anything).Return((*ClientReadResponse)(nil), errors.New("OpenFGA read error")).Once()
			},
			expectedTuples: nil,
			expectError:    true,
			description:    "should return error when ReadObjectTuples fails",
		},
		{
			name:     "filter committee relation on meeting",
			object:   "meeting:123",
			relation: "committee",
			mockSetup: func(m *MockFgaClient) {
				m.On("Read", mock.Anything, mock.MatchedBy(func(req ClientReadRequest) bool {
					return req.Object != nil && *req.Object == "meeting:123"
				}), mock.Anything).Return(&ClientReadResponse{
					Tuples: []openfga.Tuple{
						{Key: openfga.TupleKey{User: "committee:committee1", Relation: "committee", Object: "meeting:123"}},
						{Key: openfga.TupleKey{User: "user:organizer1", Relation: "organizer", Object: "meeting:123"}},
						{Key: openfga.TupleKey{User: "committee:committee2", Relation: "committee", Object: "meeting:123"}},
						{Key: openfga.TupleKey{User: "user:participant1", Relation: "participant", Object: "meeting:123"}},
					},
					ContinuationToken: "",
				}, nil).Once()
			},
			expectedTuples: []openfga.Tuple{
				{Key: openfga.TupleKey{User: "committee:committee1", Relation: "committee", Object: "meeting:123"}},
				{Key: openfga.TupleKey{User: "committee:committee2", Relation: "committee", Object: "meeting:123"}},
			},
			expectError: false,
			description: "should filter committee relations on meeting object",
		},
		{
			name:     "pagination with filtering",
			object:   "project:paginated",
			relation: "writer",
			mockSetup: func(m *MockFgaClient) {
				// First page
				m.On("Read", mock.Anything, mock.MatchedBy(func(req ClientReadRequest) bool {
					return req.Object != nil && *req.Object == "project:paginated"
				}), mock.MatchedBy(func(opts ClientReadOptions) bool {
					return opts.ContinuationToken == nil
				})).Return(&ClientReadResponse{
					Tuples: []openfga.Tuple{
						{Key: openfga.TupleKey{User: "user:writer1", Relation: "writer", Object: "project:paginated"}},
						{Key: openfga.TupleKey{User: "user:viewer1", Relation: "viewer", Object: "project:paginated"}},
					},
					ContinuationToken: "page-2",
				}, nil).Once()

				// Second page
				m.On("Read", mock.Anything, mock.MatchedBy(func(req ClientReadRequest) bool {
					return req.Object != nil && *req.Object == "project:paginated"
				}), mock.MatchedBy(func(opts ClientReadOptions) bool {
					return opts.ContinuationToken != nil && *opts.ContinuationToken == "page-2"
				})).Return(&ClientReadResponse{
					Tuples: []openfga.Tuple{
						{Key: openfga.TupleKey{User: "user:writer2", Relation: "writer", Object: "project:paginated"}},
						{Key: openfga.TupleKey{User: "user:viewer2", Relation: "viewer", Object: "project:paginated"}},
					},
					ContinuationToken: "",
				}, nil).Once()
			},
			expectedTuples: []openfga.Tuple{
				{Key: openfga.TupleKey{User: "user:writer1", Relation: "writer", Object: "project:paginated"}},
				{Key: openfga.TupleKey{User: "user:writer2", Relation: "writer", Object: "project:paginated"}},
			},
			expectError: false,
			description: "should filter across paginated results",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Create mock client and service
			mockClient := new(MockFgaClient)
			tt.mockSetup(mockClient)

			store := TupleStore{client: mockClient}

			// Execute the function
			ctx := context.Background()
			tuples, err := store.GetTuplesByRelation(ctx, tt.object, tt.relation)

			// Verify error expectations
			if tt.expectError && err == nil {
				t.Errorf("%s: expected error but got none", tt.description)
			}
			if !tt.expectError && err != nil {
				t.Errorf("%s: unexpected error: %v", tt.description, err)
			}

			// Verify tuple results
			if !tt.expectError {
				if len(tuples) != len(tt.expectedTuples) {
					t.Errorf("%s: expected %d tuples, got %d", tt.description, len(tt.expectedTuples), len(tuples))
				}
				for i, tuple := range tuples {
					if i >= len(tt.expectedTuples) {
						break
					}
					expected := tt.expectedTuples[i]
					if tuple.Key.User != expected.Key.User ||
						tuple.Key.Relation != expected.Key.Relation ||
						tuple.Key.Object != expected.Key.Object {
						t.Errorf("%s: tuple %d mismatch: got %+v, want %+v",
							tt.description, i, tuple.Key, expected.Key)
					}
					// Verify that all returned tuples have the expected relation
					if tuple.Key.Relation != tt.relation {
						t.Errorf("%s: tuple %d has wrong relation: got %s, want %s",
							tt.description, i, tuple.Key.Relation, tt.relation)
					}
				}
			}

			// Verify all expectations were met
			mockClient.AssertExpectations(t)
		})
	}
}

// TestDeleteTuplesByUserAndObject tests the DeleteTuplesByUserAndObject functionality
func TestDeleteTuplesByUserAndObject(t *testing.T) {
	tests := []struct {
		name        string
		user        string
		object      string
		mockSetup   func(*MockFgaClient)
		expectError bool
		description string
	}{
		{
			name:   "delete single tuple for user and object",
			user:   "user:123",
			object: "meeting:456",
			mockSetup: func(m *MockFgaClient) {
				// Mock ReadObjectTuples to return tuples for the object
				m.On("Read", mock.Anything, mock.MatchedBy(func(req ClientReadRequest) bool {
					return req.Object != nil && *req.Object == "meeting:456"
				}), mock.Anything).Return(&ClientReadResponse{
					Tuples: []openfga.Tuple{
						{Key: openfga.TupleKey{User: "user:123", Relation: "participant", Object: "meeting:456"}},
						{Key: openfga.TupleKey{User: "user:789", Relation: "organizer", Object: "meeting:456"}},
					},
					ContinuationToken: "",
				}, nil).Once()

				// Mock DeleteTuples to delete only the user:123 tuple
				m.On("Write", mock.Anything, mock.MatchedBy(func(req ClientWriteRequest) bool {
					return len(req.Deletes) == 1 &&
						req.Deletes[0].User == "user:123" &&
						req.Deletes[0].Relation == "participant" &&
						req.Deletes[0].Object == "meeting:456"
				}), mock.Anything).Return(&ClientWriteResponse{}, nil).Once()
			},
			expectError: false,
			description: "should delete single tuple for user on object",
		},
		{
			name:   "delete multiple tuples for user and object",
			user:   "user:456",
			object: "past_meeting:789",
			mockSetup: func(m *MockFgaClient) {
				// Mock ReadObjectTuples to return multiple tuples for the user
				m.On("Read", mock.Anything, mock.MatchedBy(func(req ClientReadRequest) bool {
					return req.Object != nil && *req.Object == "past_meeting:789"
				}), mock.Anything).Return(&ClientReadResponse{
					Tuples: []openfga.Tuple{
						{Key: openfga.TupleKey{User: "user:456", Relation: "host", Object: "past_meeting:789"}},
						{Key: openfga.TupleKey{User: "user:456", Relation: "invitee", Object: "past_meeting:789"}},
						{Key: openfga.TupleKey{User: "user:456", Relation: "attendee", Object: "past_meeting:789"}},
						{Key: openfga.TupleKey{User: "user:999", Relation: "invitee", Object: "past_meeting:789"}},
					},
					ContinuationToken: "",
				}, nil).Once()

				// Mock DeleteTuples to delete all user:456 tuples
				m.On("Write", mock.Anything, mock.MatchedBy(func(req ClientWriteRequest) bool {
					if len(req.Deletes) != 3 {
						return false
					}
					// Check that all deletes are for user:456
					for _, del := range req.Deletes {
						if del.User != "user:456" || del.Object != "past_meeting:789" {
							return false
						}
					}
					// Check that we have the expected relations
					relations := map[string]bool{
						"host":     false,
						"invitee":  false,
						"attendee": false,
					}
					for _, del := range req.Deletes {
						relations[del.Relation] = true
					}
					return relations["host"] && relations["invitee"] && relations["attendee"]
				}), mock.Anything).Return(&ClientWriteResponse{}, nil).Once()
			},
			expectError: false,
			description: "should delete all tuples for user on object",
		},
		{
			name:   "no tuples to delete",
			user:   "user:nonexistent",
			object: "meeting:123",
			mockSetup: func(m *MockFgaClient) {
				// Mock ReadObjectTuples to return tuples but none for this user
				m.On("Read", mock.Anything, mock.MatchedBy(func(req ClientReadRequest) bool {
					return req.Object != nil && *req.Object == "meeting:123"
				}), mock.Anything).Return(&ClientReadResponse{
					Tuples: []openfga.Tuple{
						{Key: openfga.TupleKey{User: "user:other1", Relation: "participant", Object: "meeting:123"}},
						{Key: openfga.TupleKey{User: "user:other2", Relation: "organizer", Object: "meeting:123"}},
					},
					ContinuationToken: "",
				}, nil).Once()

				// No Write call expected when there's nothing to delete
			},
			expectError: false,
			description: "should handle case with no tuples to delete",
		},
		{
			name:   "error reading object tuples",
			user:   "user:123",
			object: "meeting:error",
			mockSetup: func(m *MockFgaClient) {
				// Mock ReadObjectTuples to return an error
				m.On("Read", mock.Anything, mock.MatchedBy(func(req ClientReadRequest) bool {
					return req.Object != nil && *req.Object == "meeting:error"
				}), mock.Anything).Return((*ClientReadResponse)(nil), errors.New("read error")).Once()
			},
			expectError: true,
			description: "should return error when reading tuples fails",
		},
		{
			name:   "error deleting tuples",
			user:   "user:123",
			object: "meeting:456",
			mockSetup: func(m *MockFgaClient) {
				// Mock ReadObjectTuples to return tuples
				m.On("Read", mock.Anything, mock.MatchedBy(func(req ClientReadRequest) bool {
					return req.Object != nil && *req.Object == "meeting:456"
				}), mock.Anything).Return(&ClientReadResponse{
					Tuples: []openfga.Tuple{
						{Key: openfga.TupleKey{User: "user:123", Relation: "participant", Object: "meeting:456"}},
					},
					ContinuationToken: "",
				}, nil).Once()

				// Mock DeleteTuples to return an error
				m.On("Write", mock.Anything, mock.Anything, mock.Anything).
					Return((*ClientWriteResponse)(nil), errors.New("delete error")).Once()
			},
			expectError: true,
			description: "should return error when deleting tuples fails",
		},
		{
			name:   "handle paginated results",
			user:   "user:paginated",
			object: "project:large",
			mockSetup: func(m *MockFgaClient) {
				// First page
				m.On("Read", mock.Anything, mock.MatchedBy(func(req ClientReadRequest) bool {
					return req.Object != nil && *req.Object == "project:large"
				}), mock.Anything).Return(&ClientReadResponse{
					Tuples: []openfga.Tuple{
						{Key: openfga.TupleKey{User: "user:paginated", Relation: "writer", Object: "project:large"}},
						{Key: openfga.TupleKey{User: "user:other", Relation: "viewer", Object: "project:large"}},
					},
					ContinuationToken: "token1",
				}, nil).Once()

				// Second page - Note: we can't check ContinuationToken in request, it's handled internally
				m.On("Read", mock.Anything, mock.MatchedBy(func(req ClientReadRequest) bool {
					return req.Object != nil && *req.Object == "project:large"
				}), mock.Anything).Return(&ClientReadResponse{
					Tuples: []openfga.Tuple{
						{Key: openfga.TupleKey{User: "user:paginated", Relation: "viewer", Object: "project:large"}},
					},
					ContinuationToken: "",
				}, nil).Once()

				// Mock DeleteTuples to delete both tuples for user:paginated
				m.On("Write", mock.Anything, mock.MatchedBy(func(req ClientWriteRequest) bool {
					return len(req.Deletes) == 2 &&
						req.Deletes[0].User == "user:paginated" &&
						req.Deletes[1].User == "user:paginated"
				}), mock.Anything).Return(&ClientWriteResponse{}, nil).Once()
			},
			expectError: false,
			description: "should handle paginated results when reading tuples",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Create mock client
			mockClient := new(MockFgaClient)
			tt.mockSetup(mockClient)

			// Create mock cache
			mockCache := new(MockNatsKeyValue)
			// Mock cache invalidation - called when tuples are deleted
			mockCache.On("Put", mock.Anything, "inv", []byte("1")).Return(uint64(1), nil).Maybe()

			// Create service with mock client and cache
			service := newFgaService(mockClient, mockCache, false)

			// Execute the function
			err := service.DeleteTuplesByUserAndObject(context.Background(), tt.user, tt.object)

			// Verify error expectations
			if tt.expectError && err == nil {
				t.Errorf("%s: expected error but got none", tt.description)
			}
			if !tt.expectError && err != nil {
				t.Errorf("%s: unexpected error: %v", tt.description, err)
			}

			// Verify all expectations were met
			mockClient.AssertExpectations(t)
		})
	}
}

// TestGetTuplesByUserAndObject tests the GetTuplesByUserAndObject functionality
func TestGetTuplesByUserAndObject(t *testing.T) {
	tests := []struct {
		name           string
		user           string
		object         string
		mockSetup      func(*MockFgaClient)
		expectedTuples []ClientTupleKey
		expectError    bool
		description    string
	}{
		{
			name:   "get single tuple for user and object",
			user:   "user:123",
			object: "meeting:456",
			mockSetup: func(m *MockFgaClient) {
				m.On("Read", mock.Anything, mock.MatchedBy(func(req ClientReadRequest) bool {
					return req.Object != nil && *req.Object == "meeting:456"
				}), mock.Anything).Return(&ClientReadResponse{
					Tuples: []openfga.Tuple{
						{Key: openfga.TupleKey{User: "user:123", Relation: "participant", Object: "meeting:456"}},
						{Key: openfga.TupleKey{User: "user:789", Relation: "organizer", Object: "meeting:456"}},
					},
					ContinuationToken: "",
				}, nil).Once()
			},
			expectedTuples: []ClientTupleKey{
				{User: "user:123", Relation: "participant", Object: "meeting:456"},
			},
			expectError: false,
			description: "should return single tuple for user on object",
		},
		{
			name:   "get multiple tuples for user and object",
			user:   "user:456",
			object: "past_meeting:789",
			mockSetup: func(m *MockFgaClient) {
				m.On("Read", mock.Anything, mock.MatchedBy(func(req ClientReadRequest) bool {
					return req.Object != nil && *req.Object == "past_meeting:789"
				}), mock.Anything).Return(&ClientReadResponse{
					Tuples: []openfga.Tuple{
						{Key: openfga.TupleKey{User: "user:456", Relation: "host", Object: "past_meeting:789"}},
						{Key: openfga.TupleKey{User: "user:999", Relation: "invitee", Object: "past_meeting:789"}},
						{Key: openfga.TupleKey{User: "user:456", Relation: "invitee", Object: "past_meeting:789"}},
						{Key: openfga.TupleKey{User: "user:456", Relation: "attendee", Object: "past_meeting:789"}},
					},
					ContinuationToken: "",
				}, nil).Once()
			},
			expectedTuples: []ClientTupleKey{
				{User: "user:456", Relation: "host", Object: "past_meeting:789"},
				{User: "user:456", Relation: "invitee", Object: "past_meeting:789"},
				{User: "user:456", Relation: "attendee", Object: "past_meeting:789"},
			},
			expectError: false,
			description: "should return all tuples for user on object",
		},
		{
			name:   "no tuples for user",
			user:   "user:nonexistent",
			object: "meeting:123",
			mockSetup: func(m *MockFgaClient) {
				m.On("Read", mock.Anything, mock.MatchedBy(func(req ClientReadRequest) bool {
					return req.Object != nil && *req.Object == "meeting:123"
				}), mock.Anything).Return(&ClientReadResponse{
					Tuples: []openfga.Tuple{
						{Key: openfga.TupleKey{User: "user:other1", Relation: "participant", Object: "meeting:123"}},
						{Key: openfga.TupleKey{User: "user:other2", Relation: "organizer", Object: "meeting:123"}},
					},
					ContinuationToken: "",
				}, nil).Once()
			},
			expectedTuples: nil,
			expectError:    false,
			description:    "should return empty list when user has no tuples",
		},
		{
			name:   "error reading object tuples",
			user:   "user:123",
			object: "meeting:error",
			mockSetup: func(m *MockFgaClient) {
				m.On("Read", mock.Anything, mock.MatchedBy(func(req ClientReadRequest) bool {
					return req.Object != nil && *req.Object == "meeting:error"
				}), mock.Anything).Return((*ClientReadResponse)(nil), errors.New("read error")).Once()
			},
			expectedTuples: nil,
			expectError:    true,
			description:    "should return error when reading tuples fails",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Create mock client
			mockClient := new(MockFgaClient)
			tt.mockSetup(mockClient)

			// Create service with mock client
			store := TupleStore{client: mockClient}

			// Execute the function
			tuples, err := store.GetTuplesByUserAndObject(context.Background(), tt.user, tt.object)

			// Verify error expectations
			if tt.expectError && err == nil {
				t.Errorf("%s: expected error but got none", tt.description)
			}
			if !tt.expectError && err != nil {
				t.Errorf("%s: unexpected error: %v", tt.description, err)
			}

			// Verify tuple results
			if !tt.expectError {
				if len(tuples) != len(tt.expectedTuples) {
					t.Errorf("%s: expected %d tuples, got %d", tt.description, len(tt.expectedTuples), len(tuples))
				}
				for i, tuple := range tuples {
					if i >= len(tt.expectedTuples) {
						break
					}
					expected := tt.expectedTuples[i]
					if tuple.User != expected.User ||
						tuple.Relation != expected.Relation ||
						tuple.Object != expected.Object {
						t.Errorf("%s: tuple %d mismatch: got %+v, want %+v",
							tt.description, i, tuple, expected)
					}
				}
			}

			// Verify all expectations were met
			mockClient.AssertExpectations(t)
		})
	}
}

// TestSyncObjectTuples_ExcludeRelations tests the excludeRelations parameter functionality
func TestSyncObjectTuples_ExcludeRelations(t *testing.T) {
	tests := []struct {
		name             string
		object           string
		desiredRelations []ClientTupleKey
		existingTuples   []openfga.Tuple
		excludeRelations []string
		expectedWrites   int
		expectedDeletes  int
		description      string
	}{
		{
			name:   "exclude participant relations from deletion",
			object: "meeting:123",
			desiredRelations: []ClientTupleKey{
				{User: "user:*", Relation: "viewer", Object: "meeting:123"},
				{User: "user:organizer1", Relation: "organizer", Object: "meeting:123"},
			},
			existingTuples: []openfga.Tuple{
				{Key: openfga.TupleKey{User: "user:*", Relation: "viewer", Object: "meeting:123"}},
				{Key: openfga.TupleKey{User: "user:organizer1", Relation: "organizer", Object: "meeting:123"}},
				{Key: openfga.TupleKey{User: "user:participant1", Relation: "participant", Object: "meeting:123"}},
				{Key: openfga.TupleKey{User: "user:host1", Relation: "host", Object: "meeting:123"}},
			},
			excludeRelations: []string{"participant", "host"},
			expectedWrites:   0, // viewer and organizer already exist
			expectedDeletes:  0, // participant and host are excluded from deletion
			description:      "should not delete participant or host relations when excluded",
		},
		{
			name:   "exclude only host relation",
			object: "meeting:456",
			desiredRelations: []ClientTupleKey{
				{User: "user:*", Relation: "viewer", Object: "meeting:456"},
			},
			existingTuples: []openfga.Tuple{
				{Key: openfga.TupleKey{User: "user:participant1", Relation: "participant", Object: "meeting:456"}},
				{Key: openfga.TupleKey{User: "user:host1", Relation: "host", Object: "meeting:456"}},
			},
			excludeRelations: []string{"host"},
			expectedWrites:   1, // viewer needs to be added
			expectedDeletes:  1, // participant should be deleted, host excluded
			description:      "should delete participant but not host when only host is excluded",
		},
		{
			name:   "no exclusions - delete all unmatched",
			object: "meeting:789",
			desiredRelations: []ClientTupleKey{
				{User: "user:*", Relation: "viewer", Object: "meeting:789"},
			},
			existingTuples: []openfga.Tuple{
				{Key: openfga.TupleKey{User: "user:participant1", Relation: "participant", Object: "meeting:789"}},
				{Key: openfga.TupleKey{User: "user:host1", Relation: "host", Object: "meeting:789"}},
			},
			excludeRelations: []string{}, // no exclusions
			expectedWrites:   1,          // viewer needs to be added
			expectedDeletes:  2,          // both participant and host should be deleted
			description:      "should delete all unmatched relations when no exclusions specified",
		},
		{
			name:   "exclude past meeting participant relations",
			object: "past_meeting:abc",
			desiredRelations: []ClientTupleKey{
				{User: "user:*", Relation: "viewer", Object: "past_meeting:abc"},
				{User: "project:123", Relation: "project", Object: "past_meeting:abc"},
			},
			existingTuples: []openfga.Tuple{
				{Key: openfga.TupleKey{User: "user:*", Relation: "viewer", Object: "past_meeting:abc"}},
				{Key: openfga.TupleKey{User: "project:123", Relation: "project", Object: "past_meeting:abc"}},
				{Key: openfga.TupleKey{User: "user:user1", Relation: "host", Object: "past_meeting:abc"}},
				{Key: openfga.TupleKey{User: "user:user2", Relation: "invitee", Object: "past_meeting:abc"}},
				{Key: openfga.TupleKey{User: "user:user3", Relation: "attendee", Object: "past_meeting:abc"}},
			},
			excludeRelations: []string{"host", "invitee", "attendee"},
			expectedWrites:   0, // all desired relations already exist
			expectedDeletes:  0, // all participant relations are excluded
			description:      "should not delete host, invitee, or attendee relations when excluded",
		},
		{
			name:   "mixed scenario with some exclusions",
			object: "meeting:mixed",
			desiredRelations: []ClientTupleKey{
				{User: "user:*", Relation: "viewer", Object: "meeting:mixed"},
				{User: "user:new-organizer", Relation: "organizer", Object: "meeting:mixed"},
			},
			existingTuples: []openfga.Tuple{
				{Key: openfga.TupleKey{User: "user:old-organizer", Relation: "organizer", Object: "meeting:mixed"}},
				{Key: openfga.TupleKey{User: "user:participant1", Relation: "participant", Object: "meeting:mixed"}},
				{Key: openfga.TupleKey{User: "user:host1", Relation: "host", Object: "meeting:mixed"}},
			},
			excludeRelations: []string{"participant", "host"},
			expectedWrites:   2, // viewer and new-organizer need to be added
			expectedDeletes:  1, // old-organizer should be deleted, participant/host excluded
			description:      "should handle mixed writes, deletes, and exclusions correctly",
		},
		{
			name:   "groupsio_mailing_list transitioning from public to private",
			object: "groupsio_mailing_list:list-123",
			desiredRelations: []ClientTupleKey{
				{User: "user:writer1", Relation: "writer", Object: "groupsio_mailing_list:list-123"},
			},
			existingTuples: []openfga.Tuple{
				{Key: openfga.TupleKey{User: "user:*", Relation: "viewer", Object: "groupsio_mailing_list:list-123"}},
				{Key: openfga.TupleKey{User: "user:*", Relation: constants.RelationPublic, Object: "groupsio_mailing_list:list-123"}},
				{Key: openfga.TupleKey{User: "user:writer1", Relation: "writer", Object: "groupsio_mailing_list:list-123"}},
			},
			excludeRelations: []string{},
			expectedWrites:   0, // writer already exists, no new tuples to write
			expectedDeletes:  2, // the viewer and public wildcard tuples from the prior public state are stale
			description:      "should delete the viewer and public wildcard tuples while retaining the writer tuple when a public list becomes private",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Create mock client
			mockClient := new(MockFgaClient)

			// Mock the Read call to return existing tuples
			mockClient.On("Read", mock.Anything, mock.MatchedBy(func(req ClientReadRequest) bool {
				return req.Object != nil && *req.Object == tt.object
			}), mock.Anything).Return(&ClientReadResponse{
				Tuples: tt.existingTuples,
			}, nil).Once()

			// Mock the Write call if there are expected writes or deletes
			if tt.expectedWrites > 0 || tt.expectedDeletes > 0 {
				mockClient.On("Write", mock.Anything, mock.MatchedBy(func(req ClientWriteRequest) bool {
					writesCount := len(req.Writes)
					deletesCount := len(req.Deletes)
					return writesCount == tt.expectedWrites && deletesCount == tt.expectedDeletes
				}), mock.Anything, mock.Anything).Return((*ClientWriteResponse)(nil), nil).Once()
			}

			// Create mock cache bucket
			mockCache := new(MockNatsKeyValue)
			mockCache.On("Put", mock.Anything, mock.Anything, mock.Anything).Return(uint64(1), nil).Maybe()
			mockCache.On("PutString", mock.Anything, mock.Anything, mock.Anything).Return(uint64(1), nil).Maybe()

			// Create service with mock client and cache
			service := newFgaService(mockClient, mockCache, false)
			writes, deletes, err := service.SyncObjectTuples(context.Background(), tt.object, tt.desiredRelations, tt.excludeRelations...)

			// Verify no error
			if err != nil {
				t.Errorf("%s: unexpected error: %v", tt.description, err)
			}

			// Verify write count
			if len(writes) != tt.expectedWrites {
				t.Errorf("%s: expected %d writes, got %d", tt.description, tt.expectedWrites, len(writes))
			}

			// Verify delete count
			if len(deletes) != tt.expectedDeletes {
				t.Errorf("%s: expected %d deletes, got %d", tt.description, tt.expectedDeletes, len(deletes))
			}

			// Verify that excluded relations are not in the deletes list
			for _, del := range deletes {
				for _, excludedRel := range tt.excludeRelations {
					if del.Relation == excludedRel {
						t.Errorf("%s: excluded relation '%s' found in deletes list", tt.description, excludedRel)
					}
				}
			}

			// Verify all expectations were met
			mockClient.AssertExpectations(t)
		})
	}
}

// TestSyncObjectTuples_PreserveTeamGrants tests which team member grant tuples are
// preserved during a sync operation.
func TestSyncObjectTuples_PreserveTeamGrants(t *testing.T) {
	tests := []struct {
		name             string
		object           string
		desiredRelations []ClientTupleKey
		existingTuples   []openfga.Tuple
		excludeRelations []string
		expectedWrites   int
		expectedDeletes  int
		description      string
	}{
		{
			name:   "team member grants preserved during full project sync",
			object: "project:proj-1",
			desiredRelations: []ClientTupleKey{
				{User: "user:writer1", Relation: "writer", Object: "project:proj-1"},
				{User: "user:auditor1", Relation: "auditor", Object: "project:proj-1"},
			},
			existingTuples: []openfga.Tuple{
				{Key: openfga.TupleKey{User: "user:writer1", Relation: "writer", Object: "project:proj-1"}},
				{Key: openfga.TupleKey{User: "user:auditor1", Relation: "auditor", Object: "project:proj-1"}},
				{Key: openfga.TupleKey{User: "team:my-team#member", Relation: "auditor", Object: "project:proj-1"}},
				{Key: openfga.TupleKey{User: "team:other-team#member", Relation: "owner", Object: "project:proj-1"}},
			},
			expectedWrites:  0,
			expectedDeletes: 0,
			description:     "should preserve team:my-team#member and team:other-team#member tuples",
		},
		{
			name:   "team member grant preserved while stale user tuple is deleted",
			object: "project:proj-2",
			desiredRelations: []ClientTupleKey{
				{User: "user:new-writer", Relation: "writer", Object: "project:proj-2"},
			},
			existingTuples: []openfga.Tuple{
				{Key: openfga.TupleKey{User: "user:old-writer", Relation: "writer", Object: "project:proj-2"}},
				{Key: openfga.TupleKey{User: "team:my-team#member", Relation: "owner", Object: "project:proj-2"}},
			},
			expectedWrites:  1, // new-writer needs to be added
			expectedDeletes: 1, // old-writer should be deleted; team grant preserved
			description:     "should delete stale user tuple but preserve team member grant",
		},
		{
			name:   "multiple non-global team member grants are preserved",
			object: "project:proj-3",
			desiredRelations: []ClientTupleKey{
				{User: "user:*", Relation: "viewer", Object: "project:proj-3"},
			},
			existingTuples: []openfga.Tuple{
				{Key: openfga.TupleKey{User: "user:*", Relation: "viewer", Object: "project:proj-3"}},
				{Key: openfga.TupleKey{User: "team:my-team#member", Relation: "auditor", Object: "project:proj-3"}},
				{Key: openfga.TupleKey{User: "team:another-team#member", Relation: "auditor", Object: "project:proj-3"}},
				{Key: openfga.TupleKey{User: "team:team-alpha#member", Relation: "owner", Object: "project:proj-3"}},
				{Key: openfga.TupleKey{User: "team:team-beta#member", Relation: "owner", Object: "project:proj-3"}},
			},
			expectedWrites:  0,
			expectedDeletes: 0,
			description:     "should preserve team member grants on non-global relations",
		},
		{
			// delete-all path: SyncObjectTuples(ctx, object, nil) is called by genericDeleteAccessHandler.
			// Non-global team member grants are intentionally preserved even on delete-all because they
			// are managed externally to the attribute sync/indexing flow.
			name:             "delete-all path preserves non-global team grants while removing user tuples",
			object:           "project:proj-4",
			desiredRelations: nil,
			existingTuples: []openfga.Tuple{
				{Key: openfga.TupleKey{User: "user:writer1", Relation: "writer", Object: "project:proj-4"}},
				{Key: openfga.TupleKey{User: "user:auditor1", Relation: "auditor", Object: "project:proj-4"}},
				{Key: openfga.TupleKey{User: "team:my-team#member", Relation: "owner", Object: "project:proj-4"}},
			},
			expectedWrites:  0,
			expectedDeletes: 2, // user tuples deleted; team member grant preserved
			description:     "delete-all should remove user tuples but preserve non-global team member grants",
		},
		{
			name:             "stale global team grant is deleted",
			object:           "project:proj-5",
			desiredRelations: nil,
			existingTuples: []openfga.Tuple{
				{Key: openfga.TupleKey{User: "team:global-project-writers#member", Relation: "global_writer", Object: "project:proj-5"}},
			},
			expectedWrites:  0,
			expectedDeletes: 1,
			description:     "should delete a stale team member grant on a global relation",
		},
		{
			name:             "excluded global team grant is preserved",
			object:           "project:proj-6",
			desiredRelations: nil,
			existingTuples: []openfga.Tuple{
				{Key: openfga.TupleKey{User: "team:global-project-writers#member", Relation: "global_writer", Object: "project:proj-6"}},
			},
			excludeRelations: []string{"global_writer"},
			expectedWrites:   0,
			expectedDeletes:  0,
			description:      "should preserve an excluded global team member grant",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockClient := new(MockFgaClient)
			mockClient.On("Read", mock.Anything, mock.MatchedBy(func(req ClientReadRequest) bool {
				return req.Object != nil && *req.Object == tt.object
			}), mock.Anything).Return(&ClientReadResponse{
				Tuples: tt.existingTuples,
			}, nil).Once()

			if tt.expectedWrites > 0 || tt.expectedDeletes > 0 {
				mockClient.On("Write", mock.Anything, mock.MatchedBy(func(req ClientWriteRequest) bool {
					if len(req.Writes) != tt.expectedWrites || len(req.Deletes) != tt.expectedDeletes {
						return false
					}
					// Assert only global team member grants appear in deletes.
					for _, del := range req.Deletes {
						if strings.HasPrefix(del.User, "team:") && !strings.HasPrefix(del.Relation, "global_") {
							return false
						}
					}
					return true
				}), mock.Anything, mock.Anything).Return((*ClientWriteResponse)(nil), nil).Once()
			}

			mockCache := new(MockNatsKeyValue)
			mockCache.On("Put", mock.Anything, mock.Anything, mock.Anything).Return(uint64(1), nil).Maybe()
			mockCache.On("PutString", mock.Anything, mock.Anything, mock.Anything).Return(uint64(1), nil).Maybe()

			service := newFgaService(mockClient, mockCache, false)
			writes, deletes, err := service.SyncObjectTuples(
				context.Background(),
				tt.object,
				tt.desiredRelations,
				tt.excludeRelations...,
			)

			if err != nil {
				t.Errorf("%s: unexpected error: %v", tt.description, err)
			}
			if len(writes) != tt.expectedWrites {
				t.Errorf("%s: expected %d writes, got %d", tt.description, tt.expectedWrites, len(writes))
			}
			if len(deletes) != tt.expectedDeletes {
				t.Errorf("%s: expected %d deletes, got %d", tt.description, tt.expectedDeletes, len(deletes))
			}
			// Verify only global team member grant tuples appear in deletes.
			for _, del := range deletes {
				if strings.HasPrefix(del.User, "team:") && !strings.HasPrefix(del.Relation, "global_") {
					t.Errorf("%s: non-global team member grant '%s#%s' found in deletes list", tt.description, del.User, del.Relation)
				}
			}
			mockClient.AssertExpectations(t)
		})
	}
}

// makeValidationError creates an openfga.FgaApiValidationError containing the given message.
func makeValidationError(message string) openfga.FgaApiValidationError {
	req, _ := http.NewRequest("POST", "http://localhost:8080", nil) //nolint:noctx
	resp := &http.Response{
		StatusCode: 422,
		Header:     http.Header{},
		Request:    req,
	}
	body := []byte(`{"code":"validation_error","message":"` + message + `"}`)
	return openfga.NewFgaApiValidationError("Write", nil, resp, body, "store-id")
}

func TestWriteAndDeleteTuplesBatch(t *testing.T) {
	tests := []struct {
		name        string
		writes      []ClientTupleKey
		deletes     []ClientTupleKeyWithoutCondition
		mockSetup   func(*MockFgaClient)
		expectError bool
		wantSkipped []string
		description string
	}{
		{
			name: "invalid write tuple skipped and retry succeeds",
			writes: []ClientTupleKey{
				{Object: "project:5e88f157", Relation: "executive_director", User: "user:alice"},
				{Object: "project:5e88f157", Relation: "viewer", User: "user:*"},
			},
			deletes: nil,
			mockSetup: func(m *MockFgaClient) {
				// First call fails with invalid tuple error for executive_director
				m.On("Write", mock.Anything, mock.MatchedBy(func(req ClientWriteRequest) bool {
					return len(req.Writes) == 2
				}), mock.Anything).Return((*ClientWriteResponse)(nil),
					makeValidationError("Invalid tuple 'project:5e88f157#executive_director@user:alice'. Reason: relation 'project#executive_director' not found"),
				).Once()
				// Retry with only the valid tuple succeeds
				m.On("Write", mock.Anything, mock.MatchedBy(func(req ClientWriteRequest) bool {
					return len(req.Writes) == 1 && req.Writes[0].Relation == "viewer"
				}), mock.Anything).Return(&ClientWriteResponse{}, nil).Once()
			},
			expectError: false,
			wantSkipped: []string{"project:5e88f157#executive_director@user:alice"},
			description: "invalid write tuple should be removed and batch retried",
		},
		{
			name:   "invalid delete tuple skipped and retry succeeds",
			writes: nil,
			deletes: []ClientTupleKeyWithoutCondition{
				{Object: "vote_response:abc", Relation: "project", User: "project:123"},
				{Object: "vote_response:abc", Relation: "viewer", User: "user:bob"},
			},
			mockSetup: func(m *MockFgaClient) {
				// First call fails with invalid tuple error
				m.On("Write", mock.Anything, mock.MatchedBy(func(req ClientWriteRequest) bool {
					return len(req.Deletes) == 2
				}), mock.Anything).Return((*ClientWriteResponse)(nil),
					makeValidationError("Invalid tuple 'vote_response:abc#project@project:123'. Reason: relation 'vote_response#project' not found"),
				).Once()
				// Retry with only the valid delete tuple succeeds
				m.On("Write", mock.Anything, mock.MatchedBy(func(req ClientWriteRequest) bool {
					return len(req.Deletes) == 1 && req.Deletes[0].Relation == "viewer"
				}), mock.Anything).Return(&ClientWriteResponse{}, nil).Once()
			},
			expectError: false,
			description: "invalid delete tuple should be removed and batch retried",
		},
		{
			name: "all write tuples invalid returns nil",
			writes: []ClientTupleKey{
				{Object: "project:123", Relation: "executive_director", User: "user:alice"},
			},
			deletes: nil,
			mockSetup: func(m *MockFgaClient) {
				m.On("Write", mock.Anything, mock.Anything, mock.Anything).Return((*ClientWriteResponse)(nil),
					makeValidationError("Invalid tuple 'project:123#executive_director@user:alice'. Reason: relation 'project#executive_director' not found"),
				).Once()
			},
			expectError: false,
			wantSkipped: []string{"project:123#executive_director@user:alice"},
			description: "when all tuples are invalid the batch should succeed with no writes",
		},
		{
			name: "non-validation error returned as-is",
			writes: []ClientTupleKey{
				{Object: "project:123", Relation: "viewer", User: "user:alice"},
			},
			deletes: nil,
			mockSetup: func(m *MockFgaClient) {
				m.On("Write", mock.Anything, mock.Anything, mock.Anything).
					Return((*ClientWriteResponse)(nil), errors.New("network error")).Once()
			},
			expectError: true,
			description: "non-validation errors should be returned unchanged",
		},
		{
			name: "multiple invalid tuples removed one by one",
			writes: []ClientTupleKey{
				{Object: "project:abc", Relation: "executive_director", User: "user:alice"},
				{Object: "project:abc", Relation: "technical_advisor", User: "user:bob"},
				{Object: "project:abc", Relation: "viewer", User: "user:*"},
			},
			deletes: nil,
			mockSetup: func(m *MockFgaClient) {
				// First call: 3 writes, fail on executive_director
				m.On("Write", mock.Anything, mock.MatchedBy(func(req ClientWriteRequest) bool {
					return len(req.Writes) == 3
				}), mock.Anything).Return((*ClientWriteResponse)(nil),
					makeValidationError("Invalid tuple 'project:abc#executive_director@user:alice'. Reason: relation 'project#executive_director' not found"),
				).Once()
				// Second call: 2 writes, fail on technical_advisor
				m.On("Write", mock.Anything, mock.MatchedBy(func(req ClientWriteRequest) bool {
					return len(req.Writes) == 2
				}), mock.Anything).Return((*ClientWriteResponse)(nil),
					makeValidationError("Invalid tuple 'project:abc#technical_advisor@user:bob'. Reason: relation 'project#technical_advisor' not found"),
				).Once()
				// Third call: 1 write (viewer), succeeds
				m.On("Write", mock.Anything, mock.MatchedBy(func(req ClientWriteRequest) bool {
					return len(req.Writes) == 1 && req.Writes[0].Relation == "viewer"
				}), mock.Anything).Return(&ClientWriteResponse{}, nil).Once()
			},
			expectError: false,
			wantSkipped: []string{
				"project:abc#executive_director@user:alice",
				"project:abc#technical_advisor@user:bob",
			},
			description: "multiple invalid tuples should each be removed and batch retried",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockClient := new(MockFgaClient)
			tt.mockSetup(mockClient)

			store := TupleStore{client: mockClient}

			skipped, err := store.writeAndDeleteTuplesBatch(context.Background(), tt.writes, tt.deletes)

			if tt.expectError && err == nil {
				t.Errorf("%s: expected error but got nil", tt.description)
			}
			if !tt.expectError && err != nil {
				t.Errorf("%s: unexpected error: %v", tt.description, err)
			}
			assert.ElementsMatch(t, tt.wantSkipped, skipped, "%s: unexpected skipped write tuples", tt.description)

			mockClient.AssertExpectations(t)
		})
	}
}

// TestWriteCollisionIgnoreOptions asserts that the collision options value
// sets both OnDuplicateWrites and OnMissingDeletes to ignore. Per D15, a
// request mixing ignore and error semantics reverts to error for the whole
// request, so both fields must be set together.
func TestWriteCollisionIgnoreOptions(t *testing.T) {
	options := writeCollisionIgnoreOptions

	assert.Equal(t, CLIENT_WRITE_REQUEST_ON_DUPLICATE_WRITES_IGNORE, options.Conflict.OnDuplicateWrites)
	assert.Equal(t, CLIENT_WRITE_REQUEST_ON_MISSING_DELETES_IGNORE, options.Conflict.OnMissingDeletes)
}

// TestWriteAndDeleteTuplesBatchPassesCollisionIgnoreOptions asserts every
// Write call carries the collision-ignore options, including on a batch that
// mixes a genuinely new tuple with one OpenFGA reports as invalid.
func TestWriteAndDeleteTuplesBatchPassesCollisionIgnoreOptions(t *testing.T) {
	mockClient := new(MockFgaClient)
	wantOptions := writeCollisionIgnoreOptions

	mockClient.On("Write", mock.Anything, mock.Anything, wantOptions).
		Return(&ClientWriteResponse{}, nil).Once()

	store := TupleStore{client: mockClient}
	writes := []ClientTupleKey{{Object: "project:1", Relation: "viewer", User: "user:alice"}}

	_, err := store.writeAndDeleteTuplesBatch(context.Background(), writes, nil)

	assert.NoError(t, err)
	mockClient.AssertExpectations(t)
}

// TestWriteAndDeleteTuplesBatchCollisionSucceedsAsNoOp asserts that when
// OpenFGA (via the collision-ignore options) reports success for a batch
// that would otherwise collide, the batch is not treated as an error and no
// tuple is skipped: the collision never reaches this code as an error at
// all, so extractInvalidTuple's skip path is not exercised.
func TestWriteAndDeleteTuplesBatchCollisionSucceedsAsNoOp(t *testing.T) {
	mockClient := new(MockFgaClient)

	mockClient.On("Write", mock.Anything, mock.MatchedBy(func(req ClientWriteRequest) bool {
		return len(req.Writes) == 1 && len(req.Deletes) == 1
	}), mock.Anything).Return(&ClientWriteResponse{}, nil).Once()

	store := TupleStore{client: mockClient}
	writes := []ClientTupleKey{{Object: "project:1", Relation: "viewer", User: "user:alice"}}
	deletes := []ClientTupleKeyWithoutCondition{{Object: "project:1", Relation: "writer", User: "user:bob"}}

	skipped, err := store.writeAndDeleteTuplesBatch(context.Background(), writes, deletes)

	assert.NoError(t, err)
	assert.Empty(t, skipped)
	mockClient.AssertExpectations(t)
}

// TestWriteAndDeleteTuples_InvalidatesDespiteCancelledContext verifies that
// FgaService.WriteAndDeleteTuples bumps the cache invalidation key even when
// the caller's context is already cancelled at call time.
//
// This guards the context.WithoutCancel + WithTimeout invariant introduced to
// prevent stale auth decisions after partial multi-batch commits: if a batch-2
// deadline expires after batch-1 committed to OpenFGA, the parent ctx is done.
// Without a detached context, bucket.Put returns context.Canceled immediately
// and the inv key is never written, leaving cached positive results fresh for
// tuples that now exist in the store.
//
// The test pre-cancels ctx and verifies that MockNatsKeyValue.Put is called
// with a context whose Err() is nil — i.e. a fresh, live context.
func TestWriteAndDeleteTuples_InvalidatesDespiteCancelledContext(t *testing.T) {
	// Pre-cancel the caller context to simulate a deadline exceeded after
	// an earlier batch committed to OpenFGA.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	mockClient := new(MockFgaClient)
	// MockFgaClient ignores the context, so Write succeeds even with a done ctx.
	mockClient.On("Write", mock.Anything, mock.Anything, mock.Anything).
		Return(&ClientWriteResponse{}, nil).Once()

	mockKV := &MockNatsKeyValue{}
	// The key assertion: Put must be called with a live (non-done) context,
	// proving that WriteAndDeleteTuples used context.WithoutCancel to derive
	// the invalidation context rather than forwarding the cancelled parent ctx.
	mockKV.On("Put",
		mock.MatchedBy(func(invCtx context.Context) bool { return invCtx.Err() == nil }),
		"inv",
		mock.Anything,
	).Return(uint64(1), nil).Once()

	svc := newFgaService(mockClient, mockKV, false)

	writes := []ClientTupleKey{
		{Object: "project:1", Relation: "viewer", User: "user:alice"},
	}

	skipped, err := svc.WriteAndDeleteTuples(ctx, writes, nil)

	assert.NoError(t, err)
	assert.Empty(t, skipped)
	mockClient.AssertExpectations(t)
	// This expectation failing means the detached-context guarantee was broken.
	mockKV.AssertExpectations(t)
}

// TestCheckRelationshipsHigherConsistencyWindow covers when a check that has to
// go to OpenFGA asks it to skip its own check cache: only while the applicable
// invalidation marker is younger than the window, and only for the checks that
// marker made stale.
func TestCheckRelationshipsHigherConsistencyWindow(t *testing.T) {
	const staleKey = "meeting:m1#viewer@user:a"
	const unaffectedKey = "meeting:m1#viewer@user:b"
	graph := platformGraph(t)

	tests := []struct {
		name       string
		window     time.Duration
		writeAge   time.Duration
		wantNormal []string
		wantHigher []string
	}{
		{
			name:       "marker inside the window skips OpenFGA's cache",
			window:     15 * time.Second,
			writeAge:   2 * time.Second,
			wantHigher: []string{staleKey},
		},
		{
			name:       "marker older than the window uses OpenFGA's cache",
			window:     15 * time.Second,
			writeAge:   30 * time.Second,
			wantNormal: []string{staleKey},
		},
		{
			name:       "a zero window never skips OpenFGA's cache",
			window:     0,
			writeAge:   2 * time.Second,
			wantNormal: []string{staleKey},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			now := time.Now()
			current := now.Add(-time.Hour)
			e := newE2E(t, invalidationScoped, graph)
			e.kv.SetClock(func() time.Time { return current })
			e.svc = e.svc.withCheckCacheWindow(tt.window)
			e.seed(staleKey, unaffectedKey)

			current = now.Add(-tt.writeAge)
			require.NoError(t, e.svc.DeleteTuple(context.Background(), "user:a", "participant", "meeting:m1"))

			before := cacheHigherConsistency.Value()
			normal := e.check(staleKey, unaffectedKey)
			higher := e.fga.takeHigher()
			assert.Equal(t, tt.wantNormal, normal, "checks sent to OpenFGA with default consistency")
			assert.Equal(t, tt.wantHigher, higher, "checks sent to OpenFGA with higher consistency")
			assert.Equal(t, int64(len(tt.wantHigher)), cacheHigherConsistency.Value()-before,
				"cache_higher_consistency must count exactly the higher-consistency checks")
		})
	}
}

// TestCheckRelationshipsHigherConsistencyUnreadableMarker verifies the fail-safe
// path: when the applicable invalidation marker cannot be read, the check is
// treated as recent and skips OpenFGA's cache, while an unaffected user is
// still served from the cache.
func TestCheckRelationshipsHigherConsistencyUnreadableMarker(t *testing.T) {
	const staleKey = "meeting:m1#viewer@user:a"
	const unaffectedKey = "meeting:m1#viewer@user:b"
	sr := useRecordingTracer(t)
	e := newE2E(t, invalidationScoped, platformGraph(t))
	e.svc = e.svc.withCheckCacheWindow(15 * time.Second)
	e.seed(staleKey, unaffectedKey)
	e.kv.failGet = func(key string) error {
		if key == userMarkerKey("meeting", "user:a") {
			return errors.New("kv glitch")
		}
		return nil
	}

	normal := e.check(staleKey, unaffectedKey)
	higher := e.fga.takeHigher()
	assert.Empty(t, normal, "no check may use OpenFGA's cache when the marker is unreadable")
	assert.Equal(t, []string{staleKey}, higher, "the unreadable-marker check must skip OpenFGA's cache")

	lookups := spansNamed(sr, "fga_sync.cache.lookup")
	require.Len(t, lookups, 1)
	assert.Equal(t, int64(1), spanIntAttrs(lookups[0])["fga_sync.cache.lookup.higher_consistency"],
		"the lookup span must report how many checks skipped OpenFGA's cache")
}

// TestCheckRelationshipsHigherConsistencyCounterSkipsUnsentChecks verifies that
// cache_higher_consistency only counts checks whose batch was actually sent:
// when the ordinary batch fails first, the higher-consistency batch never runs.
func TestCheckRelationshipsHigherConsistencyCounterSkipsUnsentChecks(t *testing.T) {
	const recentKey = "meeting:m1#viewer@user:a"
	const missKey = "meeting:m1#viewer@user:b"
	now := time.Now()
	current := now.Add(-time.Hour)
	e := newE2E(t, invalidationScoped, platformGraph(t))
	e.kv.SetClock(func() time.Time { return current })
	e.svc = e.svc.withCheckCacheWindow(15 * time.Second)
	e.seed(recentKey)

	current = now.Add(-2 * time.Second)
	require.NoError(t, e.svc.DeleteTuple(context.Background(), "user:a", "participant", "meeting:m1"))
	e.fga.checkErr = errors.New("openfga unavailable")

	reqs, err := e.svc.ExtractCheckRequests([]byte(recentKey + "\n" + missKey))
	require.NoError(t, err)
	before := cacheHigherConsistency.Value()
	_, err = e.svc.CheckRelationships(context.Background(), reqs)

	require.Error(t, err)
	assert.Empty(t, e.fga.takeHigher(), "the higher-consistency batch must not run after the ordinary batch fails")
	assert.Equal(t, before, cacheHigherConsistency.Value(), "unsent checks must not be counted")
}

// TestCheckRelationshipsHigherConsistencyAnswersAreCached verifies that the
// answer from a higher-consistency check is written back like any other, so
// the next check is served from the cache.
func TestCheckRelationshipsHigherConsistencyAnswersAreCached(t *testing.T) {
	const staleKey = "meeting:m1#viewer@user:a"
	now := time.Now()
	current := now.Add(-time.Hour)
	e := newE2E(t, invalidationScoped, platformGraph(t))
	e.kv.SetClock(func() time.Time { return current })
	e.svc = e.svc.withCheckCacheWindow(15 * time.Second)
	e.seed(staleKey)

	current = now.Add(-2 * time.Second)
	require.NoError(t, e.svc.DeleteTuple(context.Background(), "user:a", "participant", "meeting:m1"))

	current = now.Add(-time.Second)
	assert.Empty(t, e.check(staleKey))
	assert.Equal(t, []string{staleKey}, e.fga.takeHigher(), "first check after the write skips OpenFGA's cache")

	current = now
	assert.Empty(t, e.check(staleKey))
	assert.Empty(t, e.fga.takeHigher(), "second check is served from the cache")
}

func TestCheckCacheWindowFromEnv(t *testing.T) {
	tests := []struct {
		name  string
		value string
		set   bool
		want  time.Duration
	}{
		{name: "unset uses the default", want: defaultCheckCacheWindow},
		{name: "a duration is used", value: "20s", set: true, want: 20 * time.Second},
		{name: "zero disables the window", value: "0", set: true, want: 0},
		{name: "garbage falls back to the default", value: "soon", set: true, want: defaultCheckCacheWindow},
		{name: "a negative value falls back to the default", value: "-5s", set: true, want: defaultCheckCacheWindow},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.set {
				t.Setenv(checkCacheWindowEnv, tt.value)
			} else {
				t.Setenv(checkCacheWindowEnv, "")
			}
			assert.Equal(t, tt.want, checkCacheWindowFromEnv())
		})
	}
}
