//go:build relaybench

// Package relaybench measures the CPU of 12 relays and their children against
// a local server, idle and busy. It runs on macOS only:
//
//	go test -tags relaybench -count=1 -v -timeout 60m ./test/relaybench/...
package relaybench
