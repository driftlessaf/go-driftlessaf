/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package kmsseal

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"cloud.google.com/go/kms/apiv1/kmspb"
	gax "github.com/googleapis/gax-go/v2"
)

const testKEK = "projects/p/locations/l/keyRings/r/cryptoKeys/k"

// fakeKMS is a reversible KMSClient stand-in: Encrypt XORs the plaintext with
// a fixed pad (so Decrypt is its own inverse) and both directions record the
// full request, so tests can assert what actually goes over the wire. Like
// KMS, Decrypt refuses a ciphertext it wrapped under a different AAD.
type fakeKMS struct {
	pad         byte
	failEncrypt error
	failDecrypt error

	encrypts    []*kmspb.EncryptRequest
	decrypts    []*kmspb.DecryptRequest
	lastWrapped []byte
	aads        map[string]string
}

func (f *fakeKMS) Encrypt(_ context.Context, req *kmspb.EncryptRequest, _ ...gax.CallOption) (*kmspb.EncryptResponse, error) {
	if f.failEncrypt != nil {
		return nil, f.failEncrypt
	}
	f.encrypts = append(f.encrypts, req)
	out := make([]byte, len(req.GetPlaintext()))
	for i, b := range req.GetPlaintext() {
		out[i] = b ^ f.pad
	}
	f.lastWrapped = out
	if f.aads == nil {
		f.aads = make(map[string]string)
	}
	f.aads[string(out)] = string(req.GetAdditionalAuthenticatedData())
	return &kmspb.EncryptResponse{Ciphertext: out}, nil
}

func (f *fakeKMS) Decrypt(_ context.Context, req *kmspb.DecryptRequest, _ ...gax.CallOption) (*kmspb.DecryptResponse, error) {
	if f.failDecrypt != nil {
		return nil, f.failDecrypt
	}
	f.decrypts = append(f.decrypts, req)
	if aad, ok := f.aads[string(req.GetCiphertext())]; ok && aad != string(req.GetAdditionalAuthenticatedData()) {
		return nil, errors.New("fake KMS: AAD mismatch")
	}
	out := make([]byte, len(req.GetCiphertext()))
	for i, b := range req.GetCiphertext() {
		out[i] = b ^ f.pad
	}
	return &kmspb.DecryptResponse{Plaintext: out}, nil
}

// testSealer is an unbound Sealer, which NewWithClient builds without error.
func testSealer(f *fakeKMS) *Sealer { return &Sealer{keyName: testKEK, client: f} }

func mustSealer(t *testing.T, keyName string, client KMSClient, opts ...Option) *Sealer {
	t.Helper()
	s, err := NewWithClient(keyName, client, opts...)
	if err != nil {
		t.Fatalf("NewWithClient: %v", err)
	}
	return s
}

func TestSealOpenRoundTrip(t *testing.T) {
	f := &fakeKMS{pad: 0x5a}
	s := testSealer(f)

	plaintext := make([]byte, 4096)
	if _, err := rand.Read(plaintext); err != nil {
		t.Fatalf("rand: %v", err)
	}
	sealed, err := s.Seal(t.Context(), plaintext)
	if err != nil {
		t.Fatalf("Seal: %v", err)
	}
	if bytes.Contains(sealed, plaintext[:64]) {
		t.Fatal("sealed blob contains plaintext bytes")
	}
	got, err := s.Open(t.Context(), sealed)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if !bytes.Equal(got, plaintext) {
		t.Errorf("round trip: got %d bytes differing from the sealed plaintext", len(got))
	}
	if len(f.encrypts) != 1 || len(f.decrypts) != 1 {
		t.Errorf("KMS calls (wrap/unwrap): got = %d/%d, want 1/1 (envelope keeps KMS per-wrap, not per-byte)",
			len(f.encrypts), len(f.decrypts))
	}
}

// The AAD is the property doing the cross-caller binding work — pin that both
// wire directions actually carry it (and the key name), so dropping it can
// never pass the suite while failing only against live KMS.
func TestKMSWrapCarriesTheBindingAAD(t *testing.T) {
	f := &fakeKMS{pad: 0x2c}
	s := testSealer(f)
	sealed, err := s.Seal(t.Context(), []byte("x"))
	if err != nil {
		t.Fatalf("Seal: %v", err)
	}
	if _, err := s.Open(t.Context(), sealed); err != nil {
		t.Fatalf("Open: %v", err)
	}

	enc, dec := f.encrypts[0], f.decrypts[0]
	if string(enc.GetAdditionalAuthenticatedData()) != dekWrapAAD {
		t.Errorf("Encrypt AAD: got = %q, want = %q", enc.GetAdditionalAuthenticatedData(), dekWrapAAD)
	}
	if string(dec.GetAdditionalAuthenticatedData()) != dekWrapAAD {
		t.Errorf("Decrypt AAD: got = %q, want = %q", dec.GetAdditionalAuthenticatedData(), dekWrapAAD)
	}
	if enc.GetName() != testKEK || dec.GetName() != testKEK {
		t.Errorf("KMS key name (wrap/unwrap): got = %q/%q, want both %q", enc.GetName(), dec.GetName(), testKEK)
	}
}

func TestSealUsesAFreshDEKPerCall(t *testing.T) {
	f := &fakeKMS{pad: 0x11}
	s := testSealer(f)
	if _, err := s.Seal(t.Context(), []byte("one")); err != nil {
		t.Fatalf("Seal: %v", err)
	}
	first := bytes.Clone(f.lastWrapped)
	if _, err := s.Seal(t.Context(), []byte("two")); err != nil {
		t.Fatalf("Seal: %v", err)
	}
	if bytes.Equal(first, f.lastWrapped) {
		t.Error("two Seals wrapped the same DEK; want a fresh random DEK per call")
	}
}

func TestOpenRejectsTamperedBlob(t *testing.T) {
	s := testSealer(&fakeKMS{pad: 0x33})
	sealed, err := s.Seal(t.Context(), []byte("the reference bundle grants root in the guest"))
	if err != nil {
		t.Fatalf("Seal: %v", err)
	}
	var b blob
	if err := json.Unmarshal(sealed, &b); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	b.Ciphertext[len(b.Ciphertext)/2] ^= 0x01
	tampered, err := json.Marshal(&b)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	if _, err := s.Open(t.Context(), tampered); err == nil {
		t.Error("Open(tampered): got nil error, want a hard authentication failure")
	}
}

func TestNonceSizeIsGCMs(t *testing.T) {
	aead, err := newAEAD(make([]byte, 32))
	if err != nil {
		t.Fatalf("newAEAD: %v", err)
	}
	if got := aead.NonceSize(); got != nonceSize {
		t.Errorf("GCM nonce size: got = %d, want = %d", got, nonceSize)
	}
}

func TestOpenRejectsWrongLengthNonce(t *testing.T) {
	f := &fakeKMS{pad: 0x34}
	s := testSealer(f)
	sealed, err := s.Seal(t.Context(), []byte("x"))
	if err != nil {
		t.Fatalf("Seal: %v", err)
	}
	var b blob
	if err := json.Unmarshal(sealed, &b); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	b.Nonce = nil
	short, err := json.Marshal(&b)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	if _, err := s.Open(t.Context(), short); err == nil {
		t.Error("Open(empty nonce): got nil error, want rejection")
	}
	if len(f.decrypts) != 0 {
		t.Errorf("unwraps: got = %d, want 0 (refused before KMS)", len(f.decrypts))
	}
}

func TestOpenRejectsForeignKEK(t *testing.T) {
	f := &fakeKMS{pad: 0x44}
	sealed, err := mustSealer(t, "projects/p/locations/l/keyRings/r/cryptoKeys/other", f).Seal(t.Context(), []byte("x"))
	if err != nil {
		t.Fatalf("Seal: %v", err)
	}
	if _, err := testSealer(f).Open(t.Context(), sealed); err == nil {
		t.Error("Open(foreign KEK): got nil error, want rejection before any unwrap")
	}
	if len(f.decrypts) != 0 {
		t.Errorf("unwraps: got = %d, want 0 (fail closed before touching KMS)", len(f.decrypts))
	}
}

func TestOpenRejectsUnknownVersion(t *testing.T) {
	f := &fakeKMS{pad: 0x55}
	s := testSealer(f)
	sealed, err := s.Seal(t.Context(), []byte("x"))
	if err != nil {
		t.Fatalf("Seal: %v", err)
	}
	var b blob
	if err := json.Unmarshal(sealed, &b); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	b.V = blobVersionBound + 1
	future, err := json.Marshal(&b)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	if _, err := s.Open(t.Context(), future); err == nil {
		t.Error("Open(future version): got nil error, want a clean unsupported-version rejection")
	}
	if len(f.decrypts) != 0 {
		t.Errorf("unwraps: got = %d, want 0 (version check precedes KMS)", len(f.decrypts))
	}
}

func TestOpenRejectsGarbage(t *testing.T) {
	s := testSealer(&fakeKMS{})
	if _, err := s.Open(t.Context(), []byte("not a sealed blob")); err == nil {
		t.Error("Open(garbage): got nil error, want a parse failure")
	}
}

func TestSealSurfacesWrapFailure(t *testing.T) {
	s := testSealer(&fakeKMS{failEncrypt: errors.New("kms unavailable")})
	if _, err := s.Seal(t.Context(), []byte("x")); err == nil {
		t.Error("Seal with failing wrap: got nil error, want the KMS failure surfaced")
	}
}

func TestOpenSurfacesUnwrapFailure(t *testing.T) {
	f := &fakeKMS{pad: 0x22}
	s := testSealer(f)
	sealed, err := s.Seal(t.Context(), []byte("x"))
	if err != nil {
		t.Fatalf("Seal: %v", err)
	}
	f.failDecrypt = errors.New("permission denied")
	if _, err := s.Open(t.Context(), sealed); err == nil {
		t.Error("Open with failing unwrap: got nil error, want the KMS failure surfaced")
	}
}

func TestSealOpenEmptyPlaintext(t *testing.T) {
	s := testSealer(&fakeKMS{pad: 0x66})
	sealed, err := s.Seal(t.Context(), nil)
	if err != nil {
		t.Fatalf("Seal(nil): %v", err)
	}
	got, err := s.Open(t.Context(), sealed)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if len(got) != 0 {
		t.Errorf("round trip of empty plaintext: got %d bytes, want 0", len(got))
	}
}

func TestOpenRejectsShortDEK(t *testing.T) {
	f := &fakeKMS{pad: 0x77}
	s := testSealer(f)
	sealed, err := s.Seal(t.Context(), []byte("x"))
	if err != nil {
		t.Fatalf("Seal: %v", err)
	}
	// An unwrap that returns a 16-byte key must fail the AES-256 contract, not
	// silently select AES-128.
	s2 := mustSealer(t, testKEK, &shortDEKClient{fakeKMS: f})
	if _, err := s2.Open(t.Context(), sealed); err == nil {
		t.Error("Open with a 16-byte unwrapped DEK: got nil error, want the length rejection")
	}
}

// shortDEKClient decrypts to a 16-byte key regardless of input.
type shortDEKClient struct{ *fakeKMS }

func (s *shortDEKClient) Decrypt(context.Context, *kmspb.DecryptRequest, ...gax.CallOption) (*kmspb.DecryptResponse, error) {
	return &kmspb.DecryptResponse{Plaintext: make([]byte, 16)}, nil
}

func TestNewRequiresKeyName(t *testing.T) {
	if _, _, err := New(t.Context(), ""); err == nil {
		t.Error("New(empty key): got nil error, want rejection")
	}
}

const (
	intakePurpose = "intake-run"
	rangePurpose  = "range-enrichment"
)

func TestPurposeBoundBlobOpensOnlyForItsPurpose(t *testing.T) {
	for _, tc := range []struct{ name, sealFor, openFor string }{
		{"range opened as intake", rangePurpose, intakePurpose},
		{"intake opened as range", intakePurpose, rangePurpose},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeKMS{pad: 0x3c}
			sealed, err := mustSealer(t, testKEK, f, WithPurpose(tc.sealFor)).Seal(t.Context(), []byte("checkpoint"))
			if err != nil {
				t.Fatalf("Seal: %v", err)
			}
			other := mustSealer(t, testKEK, f, WithPurpose(tc.openFor))
			if _, err := other.Open(t.Context(), sealed); err == nil {
				t.Fatal("Open under another purpose: got nil error, want refusal")
			}
			if len(f.decrypts) != 0 {
				t.Errorf("unwraps: got = %d, want 0 (purpose check precedes KMS)", len(f.decrypts))
			}

			// Rewriting the recorded purpose passes the field check, but the
			// unwrap carries the opener's AAD, which KMS refuses.
			var b blob
			if err := json.Unmarshal(sealed, &b); err != nil {
				t.Fatalf("Unmarshal: %v", err)
			}
			b.Purpose = tc.openFor
			relabelled, err := json.Marshal(&b)
			if err != nil {
				t.Fatalf("Marshal: %v", err)
			}
			if _, err := other.Open(t.Context(), relabelled); err == nil {
				t.Error("Open of a relabelled blob: got nil error, want the KMS AAD refusal")
			}
			if got := string(f.decrypts[0].GetAdditionalAuthenticatedData()); got != purposeAADPrefix+tc.openFor {
				t.Errorf("Decrypt AAD: got = %q, want = %q", got, purposeAADPrefix+tc.openFor)
			}
		})
	}
}

func TestPurposeBoundRoundTrip(t *testing.T) {
	f := &fakeKMS{pad: 0x4d}
	s := mustSealer(t, testKEK, f, WithPurpose(rangePurpose))
	sealed, err := s.Seal(t.Context(), []byte("checkpoint"))
	if err != nil {
		t.Fatalf("Seal: %v", err)
	}
	var b blob
	if err := json.Unmarshal(sealed, &b); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	if b.V != blobVersionBound || b.Purpose != rangePurpose {
		t.Errorf("blob: got = v%d %q, want = v%d %q", b.V, b.Purpose, blobVersionBound, rangePurpose)
	}
	got, err := s.Open(t.Context(), sealed)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if string(got) != "checkpoint" {
		t.Errorf("Open: got = %q, want = %q", got, "checkpoint")
	}
	want := purposeAADPrefix + rangePurpose
	if enc := string(f.encrypts[0].GetAdditionalAuthenticatedData()); enc != want {
		t.Errorf("Encrypt AAD: got = %q, want = %q", enc, want)
	}
	if dec := string(f.decrypts[0].GetAdditionalAuthenticatedData()); dec != want {
		t.Errorf("Decrypt AAD: got = %q, want = %q", dec, want)
	}
}

// Blobs sealed before a binding keep opening once it is on.
func TestPurposeBoundSealerOpensUnboundBlob(t *testing.T) {
	f := &fakeKMS{pad: 0x5e}
	sealed, err := testSealer(f).Seal(t.Context(), []byte("old"))
	if err != nil {
		t.Fatalf("Seal: %v", err)
	}
	got, err := mustSealer(t, testKEK, f, WithPurpose(intakePurpose)).Open(t.Context(), sealed)
	if err != nil {
		t.Fatalf("Open of a v1 blob under a purpose: %v", err)
	}
	if string(got) != "old" {
		t.Errorf("Open: got = %q, want = %q", got, "old")
	}
}

// A sealer with no purpose is what a release from before the binding reads
// with, so a rollback past WithUnboundSeal must find only blobs it opens.
func TestUnboundSealWritesWhatAnUnboundSealerOpens(t *testing.T) {
	f := &fakeKMS{pad: 0x6f}
	s := mustSealer(t, testKEK, f, WithPurpose(intakePurpose), WithUnboundSeal())
	sealed, err := s.Seal(t.Context(), []byte("new"))
	if err != nil {
		t.Fatalf("Seal: %v", err)
	}
	var raw map[string]any
	if err := json.Unmarshal(sealed, &raw); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	if _, ok := raw["purpose"]; ok || raw["v"] != float64(blobVersionUnbound) {
		t.Errorf("blob fields: got = v%v purpose present %t, want = v%d and no purpose", raw["v"], ok, blobVersionUnbound)
	}
	if got := string(f.encrypts[0].GetAdditionalAuthenticatedData()); got != dekWrapAAD {
		t.Errorf("Encrypt AAD: got = %q, want = %q", got, dekWrapAAD)
	}
	if _, err := testSealer(f).Open(t.Context(), sealed); err != nil {
		t.Errorf("unbound Open of a WithUnboundSeal blob: %v", err)
	}

	bound, err := mustSealer(t, testKEK, f, WithPurpose(rangePurpose)).Seal(t.Context(), []byte("range"))
	if err != nil {
		t.Fatalf("Seal: %v", err)
	}
	if _, err := s.Open(t.Context(), bound); err == nil {
		t.Error("WithUnboundSeal Open of another purpose's v2 blob: got nil error, want refusal")
	}
}

func TestUnboundSealerRefusesBoundBlob(t *testing.T) {
	f := &fakeKMS{pad: 0x70}
	sealed, err := mustSealer(t, testKEK, f, WithPurpose(rangePurpose)).Seal(t.Context(), []byte("x"))
	if err != nil {
		t.Fatalf("Seal: %v", err)
	}
	_, err = testSealer(f).Open(t.Context(), sealed)
	if err == nil || !strings.Contains(err.Error(), "this sealer has no purpose") {
		t.Errorf("unbound Open of a v2 blob: got = %v, want a refusal naming the missing purpose", err)
	}
	if len(f.decrypts) != 0 {
		t.Errorf("unwraps: got = %d, want 0", len(f.decrypts))
	}
}

func TestNewWithClientRequiresAClient(t *testing.T) {
	if _, err := NewWithClient(testKEK, nil); err == nil {
		t.Error("NewWithClient(nil client): got nil error, want rejection")
	}
}

func TestNewRejectsBadPurposeOptions(t *testing.T) {
	for _, tc := range []struct {
		name string
		opts []Option
	}{
		{"empty purpose", []Option{WithPurpose("")}},
		{"unbound seal without a purpose", []Option{WithUnboundSeal()}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := NewWithClient(testKEK, &fakeKMS{}, tc.opts...); err == nil {
				t.Error("NewWithClient: got nil error, want rejection")
			}
		})
	}
}
