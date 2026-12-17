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

// Package secrets provides common functionality for interacting
// with different cloud providers' secrets managers.
package secrets

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/tidwall/gjson"
)

// SecretAPI is the generic Secret API interface.
type SecretAPI interface {
	GetSecretValue(ctx context.Context, key string) (string, bool)
	CheckSecretExists(ctx context.Context, key string) bool
	// CreateSecret creates a new secret with the provided tags.
	// Global tags will overwrite any provided tags with the same keys.
	CreateSecret(ctx context.Context, key string, value string, tags map[string]string) error
	// UpdateSecret updates an existing secret with the provided tags.
	// Global tags will overwrite any provided tags with the same keys.
	UpdateSecret(ctx context.Context, key string, value string, tags map[string]string) error
	DeleteSecret(ctx context.Context, key string) error
}

// ErrSecretNotFound means the requested secret does not exist or a field is
// missing from a secret containing valid JSON.
var ErrSecretNotFound = errors.New("secret not found")

// ErrSecretScheduledForDeletion means the AWS store confirmed the secret is
// scheduled for deletion.
var ErrSecretScheduledForDeletion = errors.New("secret is scheduled for deletion")

type secretGetter interface {
	GetSecretValue(context.Context, string) (string, bool)
}

type secretLookup interface {
	LookupSecretValue(context.Context, string) (string, error)
}

// LookupSecretValue reads a secret from any store with a GetSecretValue method,
// SecretAPI included, and reports a missing secret separately from other
// failures. A store with a LookupSecretValue(context.Context, string)
// (string, error) method answers the call. The AWS, GCP and in-memory stores,
// and providers from NewSecretProvider, have one. For any other store, Azure
// included, a failed read returns an error that is not ErrSecretNotFound.
// A wrapper that embeds SecretAPI does not get the method from the store it
// wraps, so it must define its own LookupSecretValue to pass the answer on.
//
// The AWS and GCP stores confirm absence with a metadata call, so the caller
// also needs secretsmanager:DescribeSecret or secretmanager.secrets.get.
// Without it, a missing secret is reported as a read failure, not
// ErrSecretNotFound.
func LookupSecretValue(ctx context.Context, store secretGetter, key string) (string, error) {
	if lookup, ok := store.(secretLookup); ok {
		return lookup.LookupSecretValue(ctx, key)
	}
	value, ok := store.GetSecretValue(ctx, key)
	if !ok {
		return "", fmt.Errorf("secret %q lookup failed", key)
	}
	return value, nil
}

// SecretProviderFn is a secret API provider function type.
type SecretProviderFn func(secretsManager SecretAPI, prefix string, trimPrefix string) (SecretAPI, error)

type secretProvider struct {
	SecretAPI
	prefix     string
	trimPrefix string
}

// GetSecretValue gets the secret value.
func (s *secretProvider) GetSecretValue(ctx context.Context, key string) (string, bool) {
	secretName, field, ok := s.trimPrefixAndSplit(key)
	if !ok {
		return "", false
	}

	value, found := s.SecretAPI.GetSecretValue(ctx, secretName)
	if !found {
		return "", false
	}

	if field == "" {
		return value, true
	}

	return getJSONValue(value, field)
}

func (s *secretProvider) LookupSecretValue(ctx context.Context, key string) (string, error) {
	secretName, field, ok := s.trimPrefixAndSplit(key)
	if !ok {
		return "", fmt.Errorf("%w: %q", ErrSecretNotFound, key)
	}
	value, err := LookupSecretValue(ctx, s.SecretAPI, secretName)
	if err != nil || field == "" {
		return value, err
	}
	if fieldValue, found := getJSONValue(value, field); found {
		return fieldValue, nil
	}
	if !gjson.Valid(value) {
		return "", fmt.Errorf("secret %q value is not valid JSON", secretName)
	}
	return "", fmt.Errorf("%w: secret %q has no field %q", ErrSecretNotFound, secretName, field)
}

// CheckSecretExists checks if the secret exists.
func (s *secretProvider) CheckSecretExists(ctx context.Context, key string) bool {
	secretName, _, ok := s.trimPrefixAndSplit(key)
	if !ok {
		return false
	}

	return s.SecretAPI.CheckSecretExists(ctx, secretName)
}

// CreateSecret creates a new secret.
func (s *secretProvider) CreateSecret(ctx context.Context, key string, value string, tags map[string]string) error {
	secretName, _, ok := s.trimPrefixAndSplit(key)
	if !ok {
		return fmt.Errorf("invalid key format: %s", key)
	}

	return s.SecretAPI.CreateSecret(ctx, secretName, value, tags)
}

// UpdateSecret updates an existing secret.
func (s *secretProvider) UpdateSecret(ctx context.Context, key string, value string, tags map[string]string) error {
	secretName, _, ok := s.trimPrefixAndSplit(key)
	if !ok {
		return fmt.Errorf("invalid key format: %s", key)
	}

	return s.SecretAPI.UpdateSecret(ctx, secretName, value, tags)
}

// DeleteSecret deletes a secret.
func (s *secretProvider) DeleteSecret(ctx context.Context, key string) error {
	secretName, _, ok := s.trimPrefixAndSplit(key)
	if !ok {
		return fmt.Errorf("invalid key format: %s", key)
	}

	return s.SecretAPI.DeleteSecret(ctx, secretName)
}

// NewSecretProvider handles prefix trim and optional JSON field retrieval
func NewSecretProvider(secretsManager SecretAPI, prefix string, trimPrefix string) (SecretAPI, error) {
	secretProvider := &secretProvider{
		SecretAPI:  secretsManager,
		prefix:     prefix,
		trimPrefix: trimPrefix,
	}

	return secretProvider, nil
}

// trims the secret prefix and returns full secret ID with JSON field reference
//
//nolint:revive // confusing-results: unnamed results are clear from context
func (s *secretProvider) trimPrefixAndSplit(key string) (string, string, bool) {
	if !strings.HasPrefix(key, s.trimPrefix) {
		return "", "", false
	}

	key = strings.TrimPrefix(key, s.trimPrefix)
	if strings.Contains(key, ".") {
		parts := strings.SplitN(key, ".", 2)
		return s.prefix + parts[0], parts[1], true
	}

	return s.prefix + key, "", true
}

func getJSONValue(json string, field string) (string, bool) {
	result := gjson.Get(json, field)
	return result.String(), result.Exists()
}
