// Package testcandidate keeps the measured operation separate from fixture
// setup and output comparison. Only the overlay supplies an event recorder.
package testcandidate

import (
	"encoding/json"
	"errors"
	"os"
	"testing"
)

func Check(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// Input freezes even nondeterministically generated fixtures for all later runs.
func Input(t testing.TB, name string, generate func() []byte) []byte {
	t.Helper()
	dir := os.Getenv("METIS_CANDIDATE_INPUT")
	if dir == "" {
		return generate()
	}
	root, err := os.OpenRoot(dir)
	Check(t, err)
	defer func() { Check(t, root.Close()) }()
	if os.Getenv("METIS_CANDIDATE_FREEZE") == "1" {
		if _, err := root.Stat(name); os.IsNotExist(err) {
			data := generate()
			Check(t, root.WriteFile(name, data, 0600))
		}
	}
	data, err := root.ReadFile(name)
	Check(t, err)
	return data
}

func Begin(id string) {
	// Begin observation.
}

func End() {
	// End observation.
}

func Save(t testing.TB, id string, result any) {
	t.Helper()
	save(t, os.Getenv("METIS_CANDIDATE_OUTPUT"), id, result)
}

// Rejection preserves the actual failure separately from the frozen state
// output. A different refusal can leave exactly the same state behind.
func Rejection(t testing.TB, id string, err, want error) {
	t.Helper()
	if want == nil || !errors.Is(err, want) {
		t.Fatalf("%s: got %v, want %q", id, err, want)
	}
	save(t, os.Getenv("METIS_CANDIDATE_REJECTIONS"), id, err.Error())
}

// RejectionText is for refusals without a sentinel error.
func RejectionText(t testing.TB, id string, err error, want string) {
	t.Helper()
	if err == nil || err.Error() != want {
		t.Fatalf("%s: got %v, want %q", id, err, want)
	}
	save(t, os.Getenv("METIS_CANDIDATE_REJECTIONS"), id, err.Error())
}

func save(t testing.TB, dir, id string, result any) {
	t.Helper()
	if dir == "" {
		return
	}
	data, err := json.Marshal(result)
	Check(t, err)
	root, err := os.OpenRoot(dir)
	Check(t, err)
	defer func() { Check(t, root.Close()) }()
	Check(t, root.WriteFile(id+".json", data, 0600))
}
