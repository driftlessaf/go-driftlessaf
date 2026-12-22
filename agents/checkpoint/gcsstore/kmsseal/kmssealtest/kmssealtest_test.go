/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package kmssealtest

import (
	"testing"

	"cloud.google.com/go/kms/apiv1/kmspb"
)

func TestDecryptNeedsTheSameNameAndAAD(t *testing.T) {
	var k KMS
	enc, err := k.Encrypt(t.Context(), &kmspb.EncryptRequest{Name: "k", Plaintext: []byte("dek"), AdditionalAuthenticatedData: []byte("a")})
	if err != nil {
		t.Fatalf("Encrypt: %v", err)
	}
	for _, tc := range []struct {
		name, key, aad string
		wantErr        bool
	}{
		{"same name and AAD", "k", "a", false},
		{"other AAD", "k", "b", true},
		{"other key", "other", "a", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dec, err := k.Decrypt(t.Context(), &kmspb.DecryptRequest{Name: tc.key, Ciphertext: enc.GetCiphertext(), AdditionalAuthenticatedData: []byte(tc.aad)})
			if gotErr := err != nil; gotErr != tc.wantErr {
				t.Fatalf("Decrypt error: got = %v, want error %t", err, tc.wantErr)
			}
			if !tc.wantErr && string(dec.GetPlaintext()) != "dek" {
				t.Errorf("Decrypt: got = %q, want = %q", dec.GetPlaintext(), "dek")
			}
		})
	}
}
