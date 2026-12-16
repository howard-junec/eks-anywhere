package framework

import "testing"

func TestPhysicalSmokeCreateCategory(t *testing.T) {
	for _, tc := range []struct{ input, want string }{
		{"Error: registry: x509: certificate signed by unknown authority", "create-registry-tls"},
		{"Error: failed to resolve reference: registry manifest unknown", "create-image-fetch"},
		{"Error: cluster spec invalid [synthetic private data]", "create-preflight"},
		{"Error: waiting for control plane: context deadline exceeded", "create-provisioning-timeout"},
		{"temporary registry x509: unknown authority\nError: unidentified private detail", "create-unclassified"},
		{"Error: preflight failed\nError: unrelated final error", "create-unclassified"},
		{"other raw text that must stay private", "create-unclassified"},
	} {
		if got := physicalSmokeCreateCategory(tc.input); got != tc.want {
			t.Errorf("unexpected physical smoke category %s", got)
		}
	}
}
