// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"

	"github.com/linuxfoundation/lfx-v2-fga-sync/pkg/constants"
)

// stubNatsChecker implements natsReadyChecker for unit tests.
type stubNatsChecker struct {
	connected bool
	draining  bool
}

func (s *stubNatsChecker) IsConnected() bool { return s.connected }
func (s *stubNatsChecker) IsDraining() bool  { return s.draining }

func TestReadyzHandler(t *testing.T) {
	connected := &stubNatsChecker{connected: true, draining: false}
	disconnected := &stubNatsChecker{connected: false, draining: false}
	draining := &stubNatsChecker{connected: true, draining: true}

	tests := []struct {
		name        string
		ready       bool
		natsChecker natsReadyChecker
		wantStatus  int
		wantBody    string
	}{
		{
			name:        "pre-startup: ready flag not set",
			ready:       false,
			natsChecker: nil,
			wantStatus:  http.StatusServiceUnavailable,
			wantBody:    "not ready\n",
		},
		{
			name:        "shutdown: ready flag cleared before drain",
			ready:       false,
			natsChecker: connected,
			wantStatus:  http.StatusServiceUnavailable,
			wantBody:    "not ready\n",
		},
		{
			name:        "ready: fully initialized and NATS connected",
			ready:       true,
			natsChecker: connected,
			wantStatus:  http.StatusOK,
			wantBody:    "OK\n",
		},
		{
			name:        "ready flag set but NATS disconnected at runtime",
			ready:       true,
			natsChecker: disconnected,
			wantStatus:  http.StatusServiceUnavailable,
			wantBody:    "NATS connection not ready\n",
		},
		{
			name:        "ready flag set but NATS draining",
			ready:       true,
			natsChecker: draining,
			wantStatus:  http.StatusServiceUnavailable,
			wantBody:    "NATS connection not ready\n",
		},
		{
			name:        "ready flag set but natsChecker nil",
			ready:       true,
			natsChecker: nil,
			wantStatus:  http.StatusServiceUnavailable,
			wantBody:    "NATS connection not ready\n",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := &server{natsChecker: tt.natsChecker}
			srv.ready.Store(tt.ready)

			rec := httptest.NewRecorder()
			srv.readyzHandler(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))

			if rec.Code != tt.wantStatus {
				t.Errorf("status = %d, want %d", rec.Code, tt.wantStatus)
			}
			if got := rec.Body.String(); got != tt.wantBody {
				t.Errorf("body = %q, want %q", got, tt.wantBody)
			}
		})
	}
}

func TestLivezHandler(t *testing.T) {
	srv := &server{}
	rec := httptest.NewRecorder()
	srv.livezHandler(rec, httptest.NewRequest(http.MethodGet, "/livez", nil))

	if rec.Code != http.StatusOK {
		t.Errorf("status = %d, want %d", rec.Code, http.StatusOK)
	}
	if got := rec.Body.String(); got != "OK\n" {
		t.Errorf("body = %q, want %q", got, "OK\n")
	}
}

// TestWaitForSubscriptionWorkersReturnsWhenDrained confirms
// waitForSubscriptionWorkers returns as soon as every in-flight
// subscribeToSubject handler goroutine finishes, well before the timeout
// budget is exhausted -- the fast path shutdown depends on.
func TestWaitForSubscriptionWorkersReturnsWhenDrained(t *testing.T) {
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		time.Sleep(10 * time.Millisecond)
		wg.Done()
	}()

	start := time.Now()
	waitForSubscriptionWorkers(&wg, time.Second)
	elapsed := time.Since(start)

	assert.Less(t, elapsed, 500*time.Millisecond, "should return once workers finish, not wait out the full timeout")
}

// TestWaitForSubscriptionWorkersTimesOutOnStuckWorker confirms that a worker
// which never finishes does not block shutdown forever -- the function must
// give up once the timeout budget is spent instead of blocking on wg.Wait()
// indefinitely.
func TestWaitForSubscriptionWorkersTimesOutOnStuckWorker(t *testing.T) {
	var wg sync.WaitGroup
	wg.Add(1)
	// Deliberately never call Done before the timeout -- simulates a stuck
	// handler goroutine. Released at the end of the test via wg.Done() below
	// so it doesn't leak into other tests.
	defer wg.Done()

	start := time.Now()
	waitForSubscriptionWorkers(&wg, 50*time.Millisecond)
	elapsed := time.Since(start)

	assert.GreaterOrEqual(t, elapsed, 50*time.Millisecond, "should wait out the full timeout before giving up")
	assert.Less(t, elapsed, 500*time.Millisecond, "should give up promptly once the timeout elapses")
}

// stubKeyValue satisfies jetstream.KeyValue for bindCacheBucket tests; it is
// never called.
type stubKeyValue struct {
	jetstream.KeyValue
}

func TestBindCacheBucket(t *testing.T) {
	bound := &stubKeyValue{}
	tests := []struct {
		name         string
		bindErr      error
		useCache     bool
		wantBucket   INatsKeyValue
		wantUseCache bool
		wantErr      bool
	}{
		{name: "bound, cache on", useCache: true, wantBucket: bound, wantUseCache: true},
		{name: "bound, cache off", useCache: false, wantBucket: bound, wantUseCache: false},
		{name: "missing bucket forces cache off", bindErr: jetstream.ErrBucketNotFound, useCache: true},
		{name: "other bind error is returned", bindErr: context.DeadlineExceeded, useCache: true, wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var gotName string
			bind := func(_ context.Context, name string) (jetstream.KeyValue, error) {
				gotName = name
				if tt.bindErr != nil {
					return nil, tt.bindErr
				}
				return bound, nil
			}

			bucket, useCache, err := bindCacheBucket(context.Background(), bind, "example-bucket", tt.useCache)

			assert.Equal(t, "example-bucket", gotName)
			if tt.wantErr {
				assert.ErrorIs(t, err, tt.bindErr)
			} else {
				assert.NoError(t, err)
			}
			assert.Equal(t, tt.wantUseCache, useCache)
			if tt.wantBucket == nil {
				assert.True(t, bucket == nil, "bucket must be a nil interface so CacheLayer nil checks hold")
			} else {
				assert.Same(t, tt.wantBucket, bucket)
			}
		})
	}
}

func TestAccessCheckEnabled(t *testing.T) {
	tests := []struct {
		value string
		want  bool
	}{
		{"", true},
		{"true", true},
		{"1", true},
		{"false", false},
		{"FALSE", false},
		{"0", false},
		{"maybe", true},
		{"off", true},
	}
	for _, tt := range tests {
		t.Run(tt.value, func(t *testing.T) {
			t.Setenv(accessCheckEnvVar, tt.value)
			assert.Equal(t, tt.want, accessCheckEnabled())
		})
	}
}

func TestAccessMutationEnabled(t *testing.T) {
	tests := []struct {
		value string
		want  bool
	}{
		{"", true},
		{"true", true},
		{"1", true},
		{"false", false},
		{"FALSE", false},
		{"0", false},
		{"maybe", true},
		{"off", true},
	}
	for _, tt := range tests {
		t.Run(tt.value, func(t *testing.T) {
			t.Setenv(accessMutationEnvVar, tt.value)
			assert.Equal(t, tt.want, accessMutationEnabled())
		})
	}
}

func TestStartAccessMutationFollowsFlag(t *testing.T) {
	started := &testAccessMutationConsumeContext{closed: make(chan struct{}), events: &[]string{}}
	startErr := errors.New("boom")

	tests := []struct {
		name         string
		enabled      bool
		advisoryErr  error
		consumerErr  error
		wantCalls    []string
		wantConsumer accessMutationConsumeContext
		wantErr      string
	}{
		{name: "off starts nothing", enabled: false, wantCalls: nil},
		{name: "on starts advisory then consumer", enabled: true,
			wantCalls: []string{"advisory", "consumer"}, wantConsumer: started},
		{name: "advisory failure stops startup", enabled: true, advisoryErr: startErr,
			wantCalls: []string{"advisory"}, wantErr: "error starting max-delivery advisory subscription: boom"},
		{name: "consumer failure stops startup", enabled: true, consumerErr: startErr,
			wantCalls: []string{"advisory", "consumer"}, wantErr: "error starting access mutation consumer: boom"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var calls []string
			consumer, err := startAccessMutation(tt.enabled,
				func() error {
					calls = append(calls, "advisory")
					return tt.advisoryErr
				},
				func() (accessMutationConsumeContext, error) {
					calls = append(calls, "consumer")
					if tt.consumerErr != nil {
						return nil, tt.consumerErr
					}
					return started, nil
				},
			)
			assert.Equal(t, tt.wantCalls, calls)
			if tt.wantErr != "" {
				assert.EqualError(t, err, tt.wantErr)
				assert.Nil(t, consumer)
				return
			}
			assert.NoError(t, err)
			if tt.wantConsumer == nil {
				assert.Nil(t, consumer)
			} else {
				assert.Same(t, tt.wantConsumer, consumer)
			}
		})
	}
}

func TestQueueSubscriptionConfigsFollowAccessCheck(t *testing.T) {
	assert.Empty(t, queueSubscriptionConfigs(*setupService(), false))

	var subjects []string
	for _, config := range queueSubscriptionConfigs(*setupService(), true) {
		subjects = append(subjects, config.subject)
	}
	assert.Equal(t, []string{constants.AccessCheckSubject, constants.ReadTuplesSubject}, subjects)
}
