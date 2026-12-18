// Copyright 2026 Redpanda Data, Inc.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package secrets

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	secretmanager "cloud.google.com/go/secretmanager/apiv1"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	awssecrets "github.com/aws/aws-sdk-go-v2/service/secretsmanager"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/api/option"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestLookupSecretValueCloudErrors(t *testing.T) {
	awsMissing := fakeResponse{http.StatusBadRequest, `{"__type":"ResourceNotFoundException","message":"secret not found"}`}
	gcpMissing := fakeResponse{http.StatusNotFound, `{"error":{"code":404,"status":"NOT_FOUND","message":"secret not found"}}`}
	metadataResponses := map[string]map[string]fakeResponse{
		"AWS": {
			"missing": {http.StatusBadRequest, `{"__type":"ResourceNotFoundException","message":"secret metadata not found"}`},
			"exists":  {http.StatusOK, `{}`},
			"denied":  {http.StatusForbidden, `{"__type":"AccessDeniedException","message":"permission denied"}`},
			"deleted": {http.StatusOK, `{"DeletedDate":1765929600}`},
		},
		"GCP": {
			"missing": {http.StatusNotFound, `{"error":{"code":404,"status":"NOT_FOUND","message":"secret metadata not found"}}`},
			"exists":  {http.StatusOK, `{}`},
			"denied":  {http.StatusForbidden, `{"error":{"code":403,"status":"PERMISSION_DENIED","message":"permission denied"}}`},
		},
	}
	tests := []struct {
		name          string
		only          string
		aws           fakeResponse
		gcp           fakeResponse
		metadataCase  string
		want          string
		outcome       lookupOutcome
		pendingDelete bool
		logged        bool
		awsErrorCode  string
		gcpErrorCode  codes.Code
		wantErrorText string
	}{
		{
			name: "found",
			aws:  fakeResponse{http.StatusOK, `{"SecretString":"test-value"}`},
			gcp:  fakeResponse{http.StatusOK, `{"payload":{"data":"dGVzdC12YWx1ZQ=="}}`},
			want: "test-value",
		},
		{
			name: "missing", aws: awsMissing, gcp: gcpMissing, metadataCase: "missing",
			outcome: lookupNotFound, awsErrorCode: "ResourceNotFoundException", gcpErrorCode: codes.NotFound,
			wantErrorText: "secret metadata not found",
		},
		{
			name:         "exists without a current version",
			aws:          fakeResponse{http.StatusBadRequest, `{"__type":"ResourceNotFoundException","message":"current version unavailable"}`},
			gcp:          fakeResponse{http.StatusNotFound, `{"error":{"code":404,"status":"NOT_FOUND","message":"latest version unavailable"}}`},
			metadataCase: "exists", outcome: lookupReadFailed, awsErrorCode: "ResourceNotFoundException", gcpErrorCode: codes.NotFound,
		},
		{
			name:         "metadata denied",
			aws:          fakeResponse{http.StatusBadRequest, `{"__type":"ResourceNotFoundException","message":"current version unavailable"}`},
			gcp:          fakeResponse{http.StatusNotFound, `{"error":{"code":404,"status":"NOT_FOUND","message":"latest version unavailable"}}`},
			metadataCase: "denied", outcome: lookupReadFailed, awsErrorCode: "AccessDeniedException", gcpErrorCode: codes.PermissionDenied,
		},
		{
			name:    "read failed",
			aws:     fakeResponse{http.StatusInternalServerError, `{"__type":"InternalServiceError","message":"unavailable"}`},
			gcp:     fakeResponse{http.StatusInternalServerError, `{"error":{"code":500,"status":"INTERNAL","message":"unavailable"}}`},
			outcome: lookupReadFailed, logged: true, awsErrorCode: "InternalServiceError", gcpErrorCode: codes.Internal,
		},
		{
			name: "AWS secret pending deletion", only: "AWS",
			aws:          fakeResponse{http.StatusBadRequest, `{"__type":"InvalidRequestException","message":"secret is marked for deletion"}`},
			metadataCase: "deleted", outcome: lookupReadFailed, pendingDelete: true, logged: true, awsErrorCode: "InvalidRequestException",
		},
		{
			name: "AWS invalid request on a live secret", only: "AWS",
			aws:          fakeResponse{http.StatusBadRequest, `{"__type":"InvalidRequestException","message":"invalid request"}`},
			metadataCase: "exists", outcome: lookupReadFailed, logged: true, awsErrorCode: "InvalidRequestException",
		},
		{
			name: "AWS read denied for a missing secret", only: "AWS",
			aws:          fakeResponse{http.StatusBadRequest, `{"__type":"AccessDeniedException","message":"not authorized"}`},
			metadataCase: "missing", outcome: lookupNotFound, logged: true, awsErrorCode: "ResourceNotFoundException",
			wantErrorText: "secret metadata not found",
		},
		{
			name: "AWS read and metadata denied", only: "AWS",
			aws:          fakeResponse{http.StatusBadRequest, `{"__type":"AccessDeniedException","message":"not authorized"}`},
			metadataCase: "denied", outcome: lookupReadFailed, logged: true, awsErrorCode: "AccessDeniedException",
		},
		{
			name: "AWS read denied for an existing secret", only: "AWS",
			aws:          fakeResponse{http.StatusBadRequest, `{"__type":"AccessDeniedException","message":"not authorized"}`},
			metadataCase: "exists", outcome: lookupReadFailed, logged: true, awsErrorCode: "AccessDeniedException",
		},
		{
			name: "AWS binary payload", only: "AWS",
			aws:     fakeResponse{http.StatusOK, `{"SecretBinary":"dGVzdC12YWx1ZQ=="}`},
			outcome: lookupReadFailed, logged: true,
			wantErrorText: "secret does not have a string value",
		},
		{
			name: "GCP version without a payload", only: "GCP",
			gcp: fakeResponse{http.StatusOK, `{}`},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			for _, provider := range []string{"AWS", "GCP"} {
				if tc.only != "" && tc.only != provider {
					continue
				}
				t.Run(provider, func(t *testing.T) {
					read := tc.aws
					if provider == "GCP" {
						read = tc.gcp
					}
					var metadata *fakeResponse
					if response, ok := metadataResponses[provider][tc.metadataCase]; ok {
						metadata = &response
					}
					var logs bytes.Buffer
					store := newCloudStore(t, provider, read, metadata, slog.New(slog.NewTextHandler(&logs, nil)))

					err := requireLookupResult(t, store, tc.want, tc.outcome)
					require.Equal(t, tc.pendingDelete, errors.Is(err, ErrSecretScheduledForDeletion), "lookup error: %v", err)
					if err != nil {
						require.ErrorContains(t, err, `"test-secret"`)
					}
					requireLookupErrorCode(t, provider, err, tc.awsErrorCode, tc.gcpErrorCode)
					if tc.wantErrorText != "" {
						require.ErrorContains(t, err, tc.wantErrorText)
					}
					require.Equal(t, tc.logged, strings.Contains(logs.String(), "Failed to look up secret"), logs.String())
				})
			}
		})
	}
}

type fakeResponse struct {
	status int
	body   string
}

func newCloudStore(t *testing.T, provider string, read fakeResponse, metadata *fakeResponse, logger *slog.Logger) SecretAPI {
	t.Helper()
	matchMetadataRequest := matchAWSMetadataRequest
	if provider == "GCP" {
		matchMetadataRequest = matchGCPMetadataRequest
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		response := read
		if matchMetadataRequest(t, r) {
			if metadata == nil {
				t.Errorf("unexpected metadata request: %s", r.URL.Path)
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			response = *metadata
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(response.status)
		_, _ = fmt.Fprint(w, response.body)
	}))
	t.Cleanup(server.Close)

	if provider == "AWS" {
		client := awssecrets.NewFromConfig(aws.Config{
			Region:      "us-east-1",
			Credentials: credentials.NewStaticCredentialsProvider("test-key", "test-secret", ""),
			Retryer:     func() aws.Retryer { return aws.NopRetryer{} },
		}, func(o *awssecrets.Options) {
			o.BaseEndpoint = aws.String(server.URL)
		})
		return &awsSecretsManager{client: client, logger: logger}
	}
	client, err := secretmanager.NewRESTClient(t.Context(), option.WithEndpoint(server.URL), option.WithoutAuthentication())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, client.Close()) })
	return &gcpSecretsManager{client: client, projectID: "test-project", logger: logger}
}

type lookupOutcome int

const (
	lookupFound lookupOutcome = iota
	lookupNotFound
	lookupReadFailed
)

func requireLookupResult(t *testing.T, store SecretAPI, want string, outcome lookupOutcome) error {
	t.Helper()
	value, err := LookupSecretValue(t.Context(), store, "test-secret")
	legacyValue, ok := store.GetSecretValue(t.Context(), "test-secret")
	switch outcome {
	case lookupNotFound:
		require.ErrorIs(t, err, ErrSecretNotFound)
		require.False(t, ok)
	case lookupReadFailed:
		require.Error(t, err)
		require.NotErrorIs(t, err, ErrSecretNotFound)
		require.False(t, ok)
	default:
		require.NoError(t, err)
		require.True(t, ok)
	}
	require.Equal(t, want, legacyValue)
	require.Equal(t, want, value)
	return err
}

func requireLookupErrorCode(t *testing.T, provider string, err error, awsCode string, gcpCode codes.Code) {
	t.Helper()
	switch {
	case provider == "AWS" && awsCode != "":
		var apiErr interface{ ErrorCode() string }
		require.ErrorAs(t, err, &apiErr)
		require.Equal(t, awsCode, apiErr.ErrorCode())
	case provider == "GCP":
		require.Equal(t, gcpCode, status.Code(err))
	}
}

// matchAWSMetadataRequest reports whether r is the DescribeSecret call and
// asserts that it names the test secret.
func matchAWSMetadataRequest(t *testing.T, r *http.Request) bool {
	t.Helper()
	if !strings.HasSuffix(r.Header.Get("X-Amz-Target"), ".DescribeSecret") {
		return false
	}
	var input awssecrets.DescribeSecretInput
	if assert.NoError(t, json.NewDecoder(r.Body).Decode(&input)) {
		assert.Equal(t, "test-secret", aws.ToString(input.SecretId))
	}
	return true
}

// matchGCPMetadataRequest reports whether r is the GetSecret call and
// asserts that it names the test secret.
func matchGCPMetadataRequest(t *testing.T, r *http.Request) bool {
	t.Helper()
	if strings.HasSuffix(r.URL.Path, ":access") {
		return false
	}
	assert.Equal(t, "/v1/projects/test-project/secrets/test-secret", r.URL.Path)
	return true
}
