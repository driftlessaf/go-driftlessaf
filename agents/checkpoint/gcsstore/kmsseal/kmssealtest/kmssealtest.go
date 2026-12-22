/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package kmssealtest

import (
	"context"
	"crypto/rand"
	"errors"
	"sync"

	"cloud.google.com/go/kms/apiv1/kmspb"
	gax "github.com/googleapis/gax-go/v2"

	"chainguard.dev/driftlessaf/agents/checkpoint/gcsstore/kmsseal"
)

// KMS is a [kmsseal.KMSClient] that, like Cloud KMS, decrypts only a
// ciphertext it encrypted, under the same key name and AAD. It provides no
// confidentiality. The zero value is ready to use and safe for concurrent use.
type KMS struct {
	mu      sync.Mutex
	wrapped map[string]wrap
}

type wrap struct {
	name, aad string
	plaintext []byte
}

var _ kmsseal.KMSClient = (*KMS)(nil)

// Encrypt returns a random handle for the plaintext.
func (k *KMS) Encrypt(_ context.Context, req *kmspb.EncryptRequest, _ ...gax.CallOption) (*kmspb.EncryptResponse, error) {
	handle := make([]byte, 32)
	if _, err := rand.Read(handle); err != nil {
		return nil, err
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.wrapped == nil {
		k.wrapped = make(map[string]wrap)
	}
	k.wrapped[string(handle)] = wrap{
		name:      req.GetName(),
		aad:       string(req.GetAdditionalAuthenticatedData()),
		plaintext: append([]byte(nil), req.GetPlaintext()...),
	}
	return &kmspb.EncryptResponse{Ciphertext: handle}, nil
}

// Decrypt returns the plaintext for a handle Encrypt returned, and refuses a
// different key name or AAD.
func (k *KMS) Decrypt(_ context.Context, req *kmspb.DecryptRequest, _ ...gax.CallOption) (*kmspb.DecryptResponse, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	w, ok := k.wrapped[string(req.GetCiphertext())]
	if !ok || w.name != req.GetName() || w.aad != string(req.GetAdditionalAuthenticatedData()) {
		return nil, errors.New("kmssealtest: decryption failed")
	}
	return &kmspb.DecryptResponse{Plaintext: append([]byte(nil), w.plaintext...)}, nil
}
