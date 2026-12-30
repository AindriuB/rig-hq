//go:build relaybench

// Package relaybench measures the CPU of the relay and its children for 12
// repos against a local server, idle and busy. It runs on macOS only, with one
// process per repo (TestRelayCPU) or one serve for all (TestOneProcessCPU):
//
//	go test -tags relaybench -count=1 -v -timeout 60m ./test/relaybench/...
//
// Both together take over 40 minutes; pick one with -run.
package relaybench
