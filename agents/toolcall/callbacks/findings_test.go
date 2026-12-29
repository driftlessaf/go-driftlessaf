/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package callbacks

import (
	"encoding/json"
	"encoding/xml"
	"strings"
	"testing"
)

// Provider metadata identifies checks without becoming agent instructions.
func TestFindingProviderMetadataNotRendered(t *testing.T) {
	const externalID = "external-id-set-by-the-check-app"
	f := Finding{Kind: FindingKindCICheck, Identifier: "1", Name: "build", ExternalID: externalID, CheckAppID: 987654321}

	asJSON, err := json.Marshal(f)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	asXML, err := xml.Marshal(f)
	if err != nil {
		t.Fatalf("xml.Marshal: %v", err)
	}
	for format, got := range map[string][]byte{"JSON": asJSON, "XML": asXML} {
		for _, hidden := range []string{externalID, "987654321", "CheckAppID", "check_app_id"} {
			if strings.Contains(string(got), hidden) {
				t.Errorf("%s: got = %s, want = no %q", format, got, hidden)
			}
		}
	}
}
