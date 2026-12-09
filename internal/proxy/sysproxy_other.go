//go:build !windows

package proxy

// DetectSystemProxy is a no-op on non-Windows platforms where standard
// HTTP_PROXY / HTTPS_PROXY / ALL_PROXY environment variables are used.
func DetectSystemProxy(scheme, targetHost string) string {
	return ""
}
