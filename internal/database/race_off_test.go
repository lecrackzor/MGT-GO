//go:build !race

package database

// raceDetectorEnabled is false in a normal build; see race_on_test.go.
const raceDetectorEnabled = false
