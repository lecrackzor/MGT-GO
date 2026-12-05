//go:build race

package database

// raceDetectorEnabled lets a test that asserts an allocation RATIO skip itself
// under -race. The race detector adds its own allocations and shadow memory, so
// bytes/op measured there says nothing about the real ratio.
const raceDetectorEnabled = true
