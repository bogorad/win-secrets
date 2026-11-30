package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

const wslCommandTimeout = 60 * time.Second

// SopsClient decrypts a SOPS file under a WSL account.
type SopsClient struct {
	distro string
	user   string
	path   string
}

// NewSopsClient resolves the Windows secrets path for use in WSL.
func NewSopsClient(distro, user, path string) (*SopsClient, error) {
	absPath, err := filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("get absolute secrets path: %w", err)
	}

	output, err := runWSL(distro, user, "wslpath -a "+quoteWSLPath(forwardSlashPath(absPath)))
	if err != nil {
		return nil, fmt.Errorf("wslpath: %w", err)
	}
	wslPath := strings.TrimRight(string(output), "\r\n")
	if wslPath == "" {
		return nil, errors.New("wslpath returned an empty secrets path")
	}

	return &SopsClient{distro: distro, user: user, path: wslPath}, nil
}

func (c *SopsClient) decrypt() (map[string]any, error) {
	output, err := runWSL(c.distro, c.user, "sops decrypt --output-type json "+quoteWSLPath(c.path))
	if err != nil {
		return nil, fmt.Errorf("sops decrypt: %w", err)
	}
	return decodeSecretsTree(output)
}

func forwardSlashPath(path string) string {
	return strings.ReplaceAll(path, "\\", "/")
}

func quoteWSLPath(path string) string {
	return "'" + strings.ReplaceAll(path, "'", "'\\''") + "'"
}

func runWSL(distro, user, command string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), wslCommandTimeout)
	defer cancel()

	cmd := exec.CommandContext(ctx, "wsl.exe", "-d", distro, "-u", user, "--", command)
	configureWSLCommand(cmd)
	cmd.WaitDelay = time.Second

	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	output, err := cmd.Output()
	if err != nil {
		if ctx.Err() != nil {
			err = ctx.Err()
		}
		if message := strings.TrimSpace(stderr.String()); message != "" {
			return nil, fmt.Errorf("%w: %s", err, message)
		}
		return nil, err
	}
	return output, nil
}

func decodeSecretsTree(data []byte) (map[string]any, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()

	var tree map[string]any
	if err := dec.Decode(&tree); err != nil || tree == nil || dec.Decode(new(any)) != io.EOF {
		// Keep plaintext out of errors and logs.
		return nil, errors.New("sops returned an invalid JSON object")
	}
	return tree, nil
}

func navigateToPath(tree map[string]any, keyPath []string) (any, bool) {
	var current any = tree
	for _, key := range keyPath {
		m, ok := current.(map[string]any)
		if !ok {
			return nil, false
		}
		current, ok = m[key]
		if !ok {
			return nil, false
		}
	}
	return current, true
}

func extractKey(tree map[string]any, keyPath []string) (string, error) {
	value, exists := navigateToPath(tree, keyPath)
	if !exists {
		return "", ErrNotFound
	}
	return fmt.Sprint(value), nil
}
