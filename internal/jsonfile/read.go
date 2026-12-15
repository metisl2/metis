package jsonfile

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
)

func Read[T any](path string) (T, error) {
	var dst T
	data, err := os.ReadFile(path) // #nosec G304 -- caller-selected input file.
	if err == nil {
		err = json.Unmarshal(data, &dst)
	}
	return dst, err
}

func Strict[T any](path string) (T, error) {
	var dst T
	b, err := os.ReadFile(path) // #nosec G304 -- caller-selected input file.
	if err != nil {
		return dst, err
	}
	if !json.Valid(b) || bytes.Equal(bytes.TrimSpace(b), []byte("null")) {
		return dst, errors.New("invalid JSON configuration")
	}
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	err = d.Decode(&dst)
	return dst, err
}
