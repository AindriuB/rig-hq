package oidc

import "time"

// SetDefaultTimeout lowers the default client timeout and returns a restore func.
func SetDefaultTimeout(d time.Duration) (restore func()) {
	old := defaultTimeout
	defaultTimeout = d
	return func() { defaultTimeout = old }
}
