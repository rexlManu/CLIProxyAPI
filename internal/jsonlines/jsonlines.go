// Package jsonlines stores small lists as one JSON record per line.
package jsonlines

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/misc"
)

// Read returns all records of a file, or none when the file does not exist. It
// rejects unknown fields and extra data, so a damaged file never loads halfway.
// The records before the first bad line are returned with the error.
func Read[T any](path string) ([]T, error) {
	file, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = file.Close() }()
	var out []T
	reader := bufio.NewReader(file)
	for {
		line, errRead := reader.ReadBytes('\n')
		if len(bytes.TrimSpace(line)) > 0 {
			var value T
			decoder := json.NewDecoder(bytes.NewReader(line))
			decoder.DisallowUnknownFields()
			if err = decoder.Decode(&value); err != nil {
				return out, err
			}
			if _, err = decoder.Token(); !errors.Is(err, io.EOF) {
				return out, fmt.Errorf("unexpected data after record %d", len(out)+1)
			}
			out = append(out, value)
		}
		if errors.Is(errRead, io.EOF) {
			return out, nil
		}
		if errRead != nil {
			return out, errRead
		}
	}
}

// Encode returns the file content for values.
func Encode[T any](values []T) ([]byte, error) {
	var data bytes.Buffer
	for _, value := range values {
		line, err := json.Marshal(value)
		if err != nil {
			return nil, fmt.Errorf("encode line: %w", err)
		}
		data.Write(line)
		data.WriteByte('\n')
	}
	return data.Bytes(), nil
}

// Write replaces a file atomically. Only the owner can read it.
func Write(path string, data []byte) error {
	if err := misc.WriteFileAtomic(path, data, 0o600); err != nil {
		return fmt.Errorf("write %s: %w", filepath.Base(path), err)
	}
	return nil
}
