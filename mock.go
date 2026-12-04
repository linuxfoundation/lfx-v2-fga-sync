// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

// Package main provides the fga-sync service entry point and supporting types.
package main

import (
	"context"
	"sync"
	"time"

	nats "github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	openfga "github.com/openfga/go-sdk"
	"github.com/stretchr/testify/mock"

	. "github.com/openfga/go-sdk/client"
)

// MockFgaClient is a mock implementation of the IFgaClient interface
type MockFgaClient struct {
	mock.Mock
}

// BatchCheck implements the IFgaClient interface
func (m *MockFgaClient) Read(
	ctx context.Context,
	req ClientReadRequest,
	options ClientReadOptions,
) (*ClientReadResponse, error) {
	args := m.Called(ctx, req, options)
	//nolint:errcheck // the error is passed through to the caller
	return args.Get(0).(*ClientReadResponse), args.Error(1)
}

// Write implements the IFgaClient interface
func (m *MockFgaClient) Write(
	ctx context.Context,
	req ClientWriteRequest,
	options ClientWriteOptions,
) (*ClientWriteResponse, error) {
	args := m.Called(ctx, req, options)
	//nolint:errcheck // the error is passed through to the caller
	return args.Get(0).(*ClientWriteResponse), args.Error(1)
}

// BatchCheck implements the IFgaClient interface
func (m *MockFgaClient) BatchCheck(
	ctx context.Context,
	request ClientBatchCheckRequest,
) (*openfga.BatchCheckResponse, error) {
	args := m.Called(ctx, request)
	//nolint:errcheck // the error is passed through to the caller
	return args.Get(0).(*openfga.BatchCheckResponse), args.Error(1)
}

// BatchCheckHigherConsistency implements the IFgaClient interface
func (m *MockFgaClient) BatchCheckHigherConsistency(
	ctx context.Context,
	request ClientBatchCheckRequest,
) (*openfga.BatchCheckResponse, error) {
	args := m.Called(ctx, request)
	//nolint:errcheck // the error is passed through to the caller
	return args.Get(0).(*openfga.BatchCheckResponse), args.Error(1)
}

// ListObjects implements the IFgaClient interface
func (m *MockFgaClient) ListObjects(
	ctx context.Context,
	body ClientListObjectsRequest,
	options ClientListObjectsOptions,
) (*ClientListObjectsResponse, error) {
	args := m.Called(ctx, body, options)
	//nolint:errcheck // the error is passed through to the caller
	return args.Get(0).(*ClientListObjectsResponse), args.Error(1)
}

// ReadAuthorizationModel implements the IFgaClient interface
func (m *MockFgaClient) ReadAuthorizationModel(ctx context.Context) (*openfga.AuthorizationModel, error) {
	args := m.Called(ctx)
	//nolint:errcheck // the error is passed through to the caller
	return args.Get(0).(*openfga.AuthorizationModel), args.Error(1)
}

// MockNatsMsg is a mock implementation of the INatsMsg interface
type MockNatsMsg struct {
	mock.Mock
	reply   string
	data    []byte
	subject string
}

// Reply implements the INatsMsg interface
func (m *MockNatsMsg) Reply() string {
	return m.reply
}

// Respond implements the INatsMsg interface
func (m *MockNatsMsg) Respond(data []byte) error {
	args := m.Called(data)
	return args.Error(0)
}

// Data implements the INatsMsg interface
func (m *MockNatsMsg) Data() []byte {
	return m.data
}

// Subject implements the INatsMsg interface
func (m *MockNatsMsg) Subject() string {
	return m.subject
}

// Header implements the INatsMsg interface
func (m *MockNatsMsg) Header() nats.Header {
	return nats.Header{}
}

// CreateMockNatsMsg creates a mock NATS message that can be used in tests
func CreateMockNatsMsg(data []byte) *MockNatsMsg {
	msg := MockNatsMsg{
		data: data,
	}
	return &msg
}

// MockKeyValue is a mock implementation of jetstream.KeyValue for testing
type MockKeyValue struct {
	mock.Mock
	mu           sync.Mutex
	data         map[string][]byte
	createdTimes map[string]time.Time
	revisions    map[string]uint64
	lastRevision uint64
	returnError  error
	notFoundKeys map[string]bool
	// clock supplies creation times for Put. It defaults to time.Now; tests
	// that depend on the ordering of entries and invalidation markers set a
	// deterministic one with SetClock.
	clock func() time.Time
}

// NewMockKeyValue creates a new MockKeyValue instance
func NewMockKeyValue() *MockKeyValue {
	return &MockKeyValue{
		data:         make(map[string][]byte),
		createdTimes: make(map[string]time.Time),
		revisions:    make(map[string]uint64),
		notFoundKeys: make(map[string]bool),
		clock:        time.Now,
	}
}

// SetClock replaces the clock used to stamp entries written by Put.
func (m *MockKeyValue) SetClock(clock func() time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.clock = clock
}

// PutAt stores a value with an explicit creation time.
func (m *MockKeyValue) PutAt(key string, value []byte, created time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.store(key, value, created)
}

// store writes a value, stamping it with the next revision. The caller holds mu.
func (m *MockKeyValue) store(key string, value []byte, created time.Time) uint64 {
	m.lastRevision++
	m.data[key] = value
	m.createdTimes[key] = created
	m.revisions[key] = m.lastRevision
	return m.lastRevision
}

// Get implements the jetstream.KeyValue interface
func (m *MockKeyValue) Get(_ context.Context, key string) (jetstream.KeyValueEntry, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.returnError != nil {
		return nil, m.returnError
	}
	if m.notFoundKeys[key] {
		return nil, jetstream.ErrKeyNotFound
	}
	if data, exists := m.data[key]; exists {
		return &MockKeyValueEntry{
			key:      key,
			value:    data,
			created:  m.createdTimes[key],
			revision: m.revisions[key],
		}, nil
	}
	return nil, jetstream.ErrKeyNotFound
}

// Put implements the jetstream.KeyValue interface
func (m *MockKeyValue) Put(_ context.Context, key string, value []byte) (uint64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.returnError != nil {
		return 0, m.returnError
	}
	return m.store(key, value, m.clock()), nil
}

// Create implements the jetstream.KeyValue interface: it writes only if the key
// does not exist.
func (m *MockKeyValue) Create(_ context.Context, key string, value []byte, _ ...jetstream.KVCreateOpt) (uint64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.returnError != nil {
		return 0, m.returnError
	}
	if _, exists := m.data[key]; exists {
		return 0, jetstream.ErrKeyExists
	}
	return m.store(key, value, m.clock()), nil
}

// Update implements the jetstream.KeyValue interface: it writes only if the
// key is still at revision.
func (m *MockKeyValue) Update(_ context.Context, key string, value []byte, revision uint64) (uint64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.returnError != nil {
		return 0, m.returnError
	}
	if m.revisions[key] != revision {
		return 0, jetstream.ErrKeyExists
	}
	return m.store(key, value, m.clock()), nil
}

// PutString implements the jetstream.KeyValue interface
func (m *MockKeyValue) PutString(ctx context.Context, key, value string) (uint64, error) {
	return m.Put(ctx, key, []byte(value))
}

// Delete implements the jetstream.KeyValue interface
func (m *MockKeyValue) Delete(_ context.Context, key string, _ ...jetstream.KVDeleteOpt) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.returnError != nil {
		return m.returnError
	}
	delete(m.data, key)
	delete(m.createdTimes, key)
	return nil
}

// SetNotFound implements the jetstream.KeyValue interface
func (m *MockKeyValue) SetNotFound(key string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.notFoundKeys[key] = true
}

// SetError implements the jetstream.KeyValue interface
func (m *MockKeyValue) SetError(err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.returnError = err
}

// MockKeyValueEntry is a mock implementation of jetstream.KeyValueEntry
type MockKeyValueEntry struct {
	key      string
	value    []byte
	created  time.Time
	revision uint64
}

// Bucket returns the bucket name for this entry.
func (m *MockKeyValueEntry) Bucket() string { return "test-bucket" }

// Key returns the key for this entry.
func (m *MockKeyValueEntry) Key() string { return m.key }

// Value returns the value for this entry.
func (m *MockKeyValueEntry) Value() []byte { return m.value }

// Created returns the creation time for this entry.
func (m *MockKeyValueEntry) Created() time.Time { return m.created }

// Revision returns the revision number for this entry.
func (m *MockKeyValueEntry) Revision() uint64 { return m.revision }

// Delta returns the delta for this entry.
func (m *MockKeyValueEntry) Delta() uint64 { return 0 }

// Operation returns the operation type for this entry.
func (m *MockKeyValueEntry) Operation() jetstream.KeyValueOp { return jetstream.KeyValuePut }
