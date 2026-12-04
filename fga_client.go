// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

// Package main provides the fga-sync service entry point and supporting types.
package main

import (
	"context"

	openfga "github.com/openfga/go-sdk"

	. "github.com/openfga/go-sdk/client"
)

// IFgaClient is an interface for OpenFGA client operations used in this service.
type IFgaClient interface {
	Read(ctx context.Context, req ClientReadRequest, options ClientReadOptions) (*ClientReadResponse, error)
	Write(ctx context.Context, req ClientWriteRequest, options ClientWriteOptions) (*ClientWriteResponse, error)
	BatchCheck(ctx context.Context, request ClientBatchCheckRequest) (*openfga.BatchCheckResponse, error)
	// BatchCheckHigherConsistency is BatchCheck with OpenFGA's
	// HIGHER_CONSISTENCY preference, which bypasses OpenFGA's own check cache.
	BatchCheckHigherConsistency(ctx context.Context, request ClientBatchCheckRequest) (*openfga.BatchCheckResponse, error)
	ListObjects(
		ctx context.Context,
		body ClientListObjectsRequest,
		options ClientListObjectsOptions,
	) (*ClientListObjectsResponse, error)
	ReadAuthorizationModel(ctx context.Context) (*openfga.AuthorizationModel, error)
}

// FgaAdapter is a wrapper around the OpenFGA client that implements IFgaClient.
type FgaAdapter struct {
	OpenFgaClient
}

// BatchCheck executes a batch check request. MaxParallelRequests is pinned
// to batchCheckMaxParallelRequests (see fga.go) rather than left at the SDK
// default, so one logical BatchCheck call cannot fan out more simultaneous
// outbound HTTP requests than the concurrency budget the connection pool
// (fgaHTTPMaxConnsPerHost) and handler concurrency (subscriptionConcurrency)
// were sized for.
func (c FgaAdapter) BatchCheck(
	ctx context.Context,
	request ClientBatchCheckRequest,
) (*openfga.BatchCheckResponse, error) {
	return c.batchCheck(ctx, request, nil)
}

// BatchCheckHigherConsistency executes a batch check request with OpenFGA's
// HIGHER_CONSISTENCY preference, so the answer is not served from OpenFGA's
// check-query cache. The pool and parallelism bounds are the same as
// BatchCheck.
func (c FgaAdapter) BatchCheckHigherConsistency(
	ctx context.Context,
	request ClientBatchCheckRequest,
) (*openfga.BatchCheckResponse, error) {
	consistency := openfga.CONSISTENCYPREFERENCE_HIGHER_CONSISTENCY
	return c.batchCheck(ctx, request, &consistency)
}

func (c FgaAdapter) batchCheck(
	ctx context.Context,
	request ClientBatchCheckRequest,
	consistency *openfga.ConsistencyPreference,
) (*openfga.BatchCheckResponse, error) {
	maxParallelRequests := batchCheckMaxParallelRequests
	return c.OpenFgaClient.BatchCheck(ctx).
		Body(request).
		Options(BatchCheckOptions{MaxParallelRequests: &maxParallelRequests, Consistency: consistency}).
		Execute()
}

// Read executes a read request.
func (c FgaAdapter) Read(
	ctx context.Context,
	req ClientReadRequest,
	options ClientReadOptions,
) (*ClientReadResponse, error) {
	return c.OpenFgaClient.Read(ctx).Body(req).Options(options).Execute()
}

// Write executes a write request.
func (c FgaAdapter) Write(
	ctx context.Context,
	req ClientWriteRequest,
	options ClientWriteOptions,
) (*ClientWriteResponse, error) {
	return c.OpenFgaClient.Write(ctx).Body(req).Options(options).Execute()
}

// ListObjects executes a list objects request.
func (c FgaAdapter) ListObjects(
	ctx context.Context,
	body ClientListObjectsRequest,
	options ClientListObjectsOptions,
) (*ClientListObjectsResponse, error) {
	return c.OpenFgaClient.ListObjects(ctx).Body(body).Options(options).Execute()
}

// ReadAuthorizationModel fetches the authorization model this client is
// configured with (OPENFGA_AUTH_MODEL_ID).
func (c FgaAdapter) ReadAuthorizationModel(ctx context.Context) (*openfga.AuthorizationModel, error) {
	resp, err := c.OpenFgaClient.ReadAuthorizationModel(ctx).Execute()
	if err != nil {
		return nil, err
	}
	return resp.AuthorizationModel, nil
}
