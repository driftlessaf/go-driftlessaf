/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package kmsseal

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"

	kms "cloud.google.com/go/kms/apiv1"
	"cloud.google.com/go/kms/apiv1/kmspb"
	gax "github.com/googleapis/gax-go/v2"

	"chainguard.dev/driftlessaf/agents/checkpoint/gcsstore"
)

// dekWrapAAD binds every KMS DEK wrap of an unbound (v1) blob to this
// package, so a DEK wrapped here cannot be unwrapped through another caller of
// the same KEK, and the reverse.
const dekWrapAAD = "driftlessaf/checkpoint/gcsstore/kmsseal:dek:v1"

// purposeAADPrefix starts the AAD of a purpose-bound (v2) wrap; the purpose
// follows it, so two purposes never share an AAD.
const purposeAADPrefix = "driftlessaf/checkpoint/gcsstore/kmsseal:dek:v2:purpose:"

// Blob format versions. Open refuses any other before calling KMS.
const (
	blobVersionUnbound = 1
	blobVersionBound   = 2
)

// blob is the single stored object: the wrapped DEK plus the locally
// AEAD-encrypted payload (see the gcsstore package doc's SEAL/OPEN diagram).
type blob struct {
	// V is the blob format version; Open rejects versions it doesn't know.
	V int `json:"v"`
	// Purpose is what a v2 blob was sealed for. It is also in the wrap's AAD,
	// so KMS refuses the unwrap under any other purpose even if this field is
	// edited.
	Purpose string `json:"purpose,omitempty"`
	// KEK names the KMS crypto key the DEK is wrapped under, recorded so Open
	// can fail closed on a blob sealed under a different key.
	KEK string `json:"kek"`
	// WrappedDEK is the KMS-encrypted data-encryption key.
	WrappedDEK []byte `json:"wrapped_dek"`
	// Nonce is the AES-GCM nonce for Ciphertext.
	Nonce []byte `json:"nonce"`
	// Ciphertext is the AES-256-GCM sealed payload (auth tag included).
	Ciphertext []byte `json:"ciphertext"`
}

// KMSClient is the subset of *kms.KeyManagementClient the sealer drives, so
// tests can pass a fake that checks the AAD (kmssealtest.KMS).
type KMSClient interface {
	Encrypt(ctx context.Context, req *kmspb.EncryptRequest, opts ...gax.CallOption) (*kmspb.EncryptResponse, error)
	Decrypt(ctx context.Context, req *kmspb.DecryptRequest, opts ...gax.CallOption) (*kmspb.DecryptResponse, error)
}

var _ KMSClient = (*kms.KeyManagementClient)(nil)

// Sealer is a [gcsstore.Sealer] that envelope-encrypts each payload under a
// fresh AES-256-GCM DEK wrapped by a Cloud KMS KEK; Open of a modified blob
// fails. It cannot tell one whole valid blob from another of the same purpose
// (or both unbound): callers that need that put their own key in the payload
// and check it after Open. Construct with [New]; the zero value is unusable.
type Sealer struct {
	keyName     string
	bound       bool
	purpose     string
	unboundSeal bool
	client      KMSClient
}

// Option configures a Sealer.
type Option func(*Sealer)

// WithPurpose binds the Sealer to purpose. Seal writes v2 blobs whose DEK wrap
// carries purpose in its AAD, and Open refuses a v2 blob of any other purpose.
// Open still reads unbound v1 blobs, so blobs sealed before the binding keep
// opening.
func WithPurpose(purpose string) Option {
	return func(s *Sealer) { s.bound, s.purpose = true, purpose }
}

// WithUnboundSeal keeps Seal writing v1 blobs while Open already checks v2
// purposes, so a reader that knows only v1 still opens everything this
// Sealer writes. Use it while moving a store to WithPurpose.
func WithUnboundSeal() Option {
	return func(s *Sealer) { s.unboundSeal = true }
}

var _ gcsstore.Sealer = (*Sealer)(nil)

// New returns a Sealer whose DEKs are wrapped by the Cloud KMS symmetric key
// keyName (projects/<p>/locations/<l>/keyRings/<r>/cryptoKeys/<k>). Sealing
// requires Encrypt on the key, opening requires Decrypt — grant the caller
// only the direction(s) it needs. The returned close func releases the KMS
// client; call it at process shutdown.
func New(ctx context.Context, keyName string, opts ...Option) (*Sealer, func() error, error) {
	s, err := newSealer(keyName, opts)
	if err != nil {
		return nil, nil, err
	}
	client, err := kms.NewKeyManagementClient(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("kmsseal: building KMS client: %w", err)
	}
	s.client = client
	return s, client.Close, nil
}

// NewWithClient is New over a KMS client the caller owns and closes.
func NewWithClient(keyName string, client KMSClient, opts ...Option) (*Sealer, error) {
	if client == nil {
		return nil, errors.New("kmsseal: client is required")
	}
	s, err := newSealer(keyName, opts)
	if err != nil {
		return nil, err
	}
	s.client = client
	return s, nil
}

// newSealer validates keyName and opts; the caller sets the client.
func newSealer(keyName string, opts []Option) (*Sealer, error) {
	if keyName == "" {
		return nil, errors.New("kmsseal: keyName is required")
	}
	s := &Sealer{keyName: keyName}
	for _, opt := range opts {
		opt(s)
	}
	if s.bound && s.purpose == "" {
		return nil, errors.New("kmsseal: WithPurpose needs a non-empty purpose")
	}
	if s.unboundSeal && !s.bound {
		return nil, errors.New("kmsseal: WithUnboundSeal needs WithPurpose")
	}
	return s, nil
}

// wrapAAD is the KMS AAD for a blob of version v bound to purpose.
func wrapAAD(v int, purpose string) []byte {
	if v == blobVersionBound {
		return []byte(purposeAADPrefix + purpose)
	}
	return []byte(dekWrapAAD)
}

// Seal envelope-encrypts plaintext: fresh 256-bit DEK, AES-GCM with a random
// nonce, DEK wrapped via KMS under the blob's AAD, all stored as one
// self-contained JSON blob. The blob is v2, bound to the Sealer's purpose,
// unless the Sealer has none or seals unbound.
func (s *Sealer) Seal(ctx context.Context, plaintext []byte) ([]byte, error) {
	dek := make([]byte, 32)
	if _, err := rand.Read(dek); err != nil {
		return nil, fmt.Errorf("kmsseal: generating DEK: %w", err)
	}
	aead, err := newAEAD(dek)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, nonceSize)
	if _, err := rand.Read(nonce); err != nil {
		return nil, fmt.Errorf("kmsseal: generating nonce: %w", err)
	}
	v, purpose := blobVersionBound, s.purpose
	if !s.bound || s.unboundSeal {
		v, purpose = blobVersionUnbound, ""
	}
	resp, err := s.client.Encrypt(ctx, &kmspb.EncryptRequest{
		Name:                        s.keyName,
		Plaintext:                   dek,
		AdditionalAuthenticatedData: wrapAAD(v, purpose),
	})
	if err != nil {
		return nil, fmt.Errorf("kmsseal: wrap DEK: %w", err)
	}
	return json.Marshal(&blob{
		V:          v,
		Purpose:    purpose,
		KEK:        s.keyName,
		WrappedDEK: resp.GetCiphertext(),
		Nonce:      nonce,
		Ciphertext: aead.Seal(nil, nonce, plaintext, nil),
	})
}

// Open reverses Seal: unwrap the DEK via KMS, then decrypt AND authenticate
// the payload. A blob of an unknown format version, sealed under a different
// KEK or for a different purpose, or whose stored bytes were modified is a
// hard error — never silently returned data.
func (s *Sealer) Open(ctx context.Context, ciphertext []byte) ([]byte, error) {
	var b blob
	if err := json.Unmarshal(ciphertext, &b); err != nil {
		return nil, fmt.Errorf("kmsseal: parsing sealed blob: %w", err)
	}
	switch b.V {
	case blobVersionUnbound:
	case blobVersionBound:
		if !s.bound {
			return nil, fmt.Errorf("kmsseal: blob sealed for purpose %q, but this sealer has no purpose (WithPurpose)", b.Purpose)
		}
		if b.Purpose != s.purpose {
			return nil, fmt.Errorf("kmsseal: blob sealed for purpose %q, not this sealer's %q", b.Purpose, s.purpose)
		}
	default:
		return nil, fmt.Errorf("kmsseal: unsupported blob version %d (this reader knows %d and %d)", b.V, blobVersionUnbound, blobVersionBound)
	}
	if b.KEK != s.keyName {
		return nil, fmt.Errorf("kmsseal: blob sealed under KEK %q, not this sealer's %q", b.KEK, s.keyName)
	}
	// GCM panics on a nonce of the wrong length.
	if len(b.Nonce) != nonceSize {
		return nil, fmt.Errorf("kmsseal: nonce is %d bytes, want %d", len(b.Nonce), nonceSize)
	}
	// The AAD comes from the Sealer's purpose, not the blob's, so KMS is the
	// check that holds.
	resp, err := s.client.Decrypt(ctx, &kmspb.DecryptRequest{
		Name:                        s.keyName,
		Ciphertext:                  b.WrappedDEK,
		AdditionalAuthenticatedData: wrapAAD(b.V, s.purpose),
	})
	if err != nil {
		return nil, fmt.Errorf("kmsseal: unwrap DEK: %w", err)
	}
	dek := resp.GetPlaintext()
	// The unwrap is trusted KMS output, but hold the AES-256 contract anyway:
	// a shorter key would silently select AES-128/192 rather than fail.
	if len(dek) != 32 {
		return nil, fmt.Errorf("kmsseal: unwrapped DEK is %d bytes, want 32", len(dek))
	}
	aead, err := newAEAD(dek)
	if err != nil {
		return nil, err
	}
	plaintext, err := aead.Open(nil, b.Nonce, b.Ciphertext, nil)
	if err != nil {
		return nil, fmt.Errorf("kmsseal: decrypting payload (tampered or corrupt blob): %w", err)
	}
	return plaintext, nil
}

// nonceSize is GCM's standard nonce size, which cipher.NewGCM uses.
const nonceSize = 12

// newAEAD builds the AES-256-GCM AEAD for a 32-byte DEK.
func newAEAD(dek []byte) (cipher.AEAD, error) {
	block, err := aes.NewCipher(dek)
	if err != nil {
		return nil, fmt.Errorf("kmsseal: building cipher: %w", err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("kmsseal: building AEAD: %w", err)
	}
	return aead, nil
}
