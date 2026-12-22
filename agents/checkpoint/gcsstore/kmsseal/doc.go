/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

// Package kmsseal is the production [gcsstore.Sealer]: each Seal encrypts the
// payload under a fresh AES-256-GCM key wrapped by a Cloud KMS KEK, so reading
// needs both storage access and KMS Decrypt. The wrap's AAD binds the key to
// this package, and with [WithPurpose] to the caller's purpose. The blob is one
// self-contained JSON object; see [Sealer] for what it cannot detect.
package kmsseal
