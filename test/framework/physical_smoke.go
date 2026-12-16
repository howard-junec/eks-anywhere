package framework

import "strings"

// Only return fixed categories from the final CLI error. An observation in unrelated
// startup output cannot establish which operation failed.
func physicalSmokeCreateCategory(output string) string {
	var last string
	for _, line := range strings.Split(output, "\n") {
		current := strings.ToLower(strings.TrimSpace(line))
		if strings.HasPrefix(current, "error:") {
			last = current
		}
	}
	has := func(terms ...string) bool {
		for _, term := range terms {
			if strings.Contains(last, term) {
				return true
			}
		}
		return false
	}
	image := has("registry", "pull image", "pulling image", "pull access denied", "fetch image", "pull manifest", "resolve reference", "manifest unknown")
	switch {
	case image && has("x509:", "tls handshake", "unknown authority"):
		return "create-registry-tls"
	case image && has("failed", "denied", "not found", "manifest unknown", "unauthorized", "connection refused"):
		return "create-image-fetch"
	case has("preflight", "pre-flight", "cluster spec invalid", "validation failed"):
		return "create-preflight"
	case has("timed out", "deadline exceeded", "timeout expired") && has("control plane", "control-plane", "waiting for machine", "provisioning", "waiting for nodes"):
		return "create-provisioning-timeout"
	default:
		return "create-unclassified"
	}
}
