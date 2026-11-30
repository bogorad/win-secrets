package main

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestParseSopsKeyPath(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		expected []string
	}{
		{
			name:     "simple top-level key",
			input:    "/secrets/vaultwarden_admin_token",
			expected: []string{"vaultwarden_admin_token"},
		},
		{
			name:     "nested key",
			input:    "/secrets/postgres/admin_pass",
			expected: []string{"postgres", "admin_pass"},
		},
		{
			name:     "deeply nested key",
			input:    "/secrets/aws/hosted_zone_id_bogorad_eu",
			expected: []string{"aws", "hosted_zone_id_bogorad_eu"},
		},
		{
			name:     "key with .yaml extension",
			input:    "/secrets/postgres/test_pass.yaml",
			expected: []string{"postgres", "test_pass"},
		},
		{
			name:     "key with .txt extension",
			input:    "/secrets/codeium_config.txt",
			expected: []string{"codeium_config"},
		},
		{
			name:     "invalid path - no secrets prefix",
			input:    "/other/path",
			expected: nil,
		},
		{
			name:     "invalid path - empty",
			input:    "",
			expected: nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := parseSopsKeyPath(tt.input)

			if tt.expected == nil {
				if result != nil {
					t.Errorf("Expected nil, got %v", result)
				}
				return
			}

			if len(result) != len(tt.expected) {
				t.Errorf("Expected length %d, got %d", len(tt.expected), len(result))
				return
			}

			for i := range result {
				if result[i] != tt.expected[i] {
					t.Errorf("At index %d: expected %s, got %s", i, tt.expected[i], result[i])
				}
			}
		})
	}
}

func TestForwardSlashPath(t *testing.T) {
	const path = `C:\Users\Test User\AppData\Local\Temp\secrets.yaml`
	const want = "C:/Users/Test User/AppData/Local/Temp/secrets.yaml"
	if got := forwardSlashPath(path); got != want {
		t.Errorf("forwardSlashPath(%q) = %q, want %q", path, got, want)
	}
}

func TestQuoteWSLPath(t *testing.T) {
	const path = `/mnt/c/Users/O'Neil (Work)/$temp/secrets.yaml`
	const want = `'/mnt/c/Users/O'\''Neil (Work)/$temp/secrets.yaml'`
	if got := quoteWSLPath(path); got != want {
		t.Errorf("quoteWSLPath(%q) = %q, want %q", path, got, want)
	}
}

func TestExtractKey(t *testing.T) {
	tree, err := decodeSecretsTree([]byte(`{"nested":{"text":"value","number":9007199254740993,"flag":true,"list":[1,2]}}`))
	if err != nil {
		t.Fatal(err)
	}
	for key, want := range map[string]string{
		"text":   "value",
		"number": "9007199254740993",
		"flag":   "true",
		"list":   "[1 2]",
	} {
		got, err := extractKey(tree, []string{"nested", key})
		if err != nil || got != want {
			t.Errorf("extractKey(nested/%s) = %q, %v, want %q", key, got, err, want)
		}
	}
	for _, path := range [][]string{{"nested", "missing"}, {"nested", "text", "child"}} {
		if _, err := extractKey(tree, path); !errors.Is(err, ErrNotFound) {
			t.Errorf("extractKey(%v) returned %v, want ErrNotFound", path, err)
		}
	}
}

func TestSecretsCache(t *testing.T) {
	loads := 0
	fs := &SopsFS{
		loadSecrets: func() (map[string]any, error) {
			loads++
			return map[string]any{"first": "one", "second": "two"}, nil
		},
	}

	for path, want := range map[string]string{
		"/secrets/first":  "one",
		"/secrets/second": "two",
	} {
		if got, err := fs.readSecret(path); err != nil || got != want {
			t.Fatalf("readSecret(%q) = %q, %v, want %q", path, got, err, want)
		}
	}
	if loads != 1 {
		t.Fatalf("read two keys with %d loads, want one", loads)
	}

	fs.secretsLoaded = time.Now().Add(-secretCacheTTL)
	if _, err := fs.readSecret("/secrets/first"); err != nil {
		t.Fatal(err)
	}
	if loads != 2 {
		t.Errorf("got %d total loads after cache expiry, want two", loads)
	}
}

func TestFileWatcherReloadsCache(t *testing.T) {
	testFile := filepath.Join(t.TempDir(), "secrets.json")
	if err := os.WriteFile(testFile, []byte(`{"key":"initial"}`), 0600); err != nil {
		t.Fatal(err)
	}

	loads := make(chan struct{}, 8)
	fs, err := NewSopsFS(func() (map[string]any, error) {
		loads <- struct{}{}
		data, err := os.ReadFile(testFile)
		if err != nil {
			return nil, err
		}
		return decodeSecretsTree(data)
	}, testFile)
	if err != nil {
		t.Fatal(err)
	}
	defer fs.StopWatcher()
	<-loads

	for _, content := range []string{`{"key":"intermediate"}`, `{"key":"updated"}`} {
		if err := os.WriteFile(testFile, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}

	select {
	case <-loads:
	case <-time.After(5 * time.Second):
		t.Fatal("file watcher did not reload the cache")
	}
	if got, err := fs.readSecret("/secrets/key"); err != nil || got != "updated" {
		t.Errorf("readSecret after file change = %q, %v, want updated", got, err)
	}

	select {
	case <-loads:
		t.Error("file watcher reloaded more than once for rapid changes")
	case <-time.After(2 * fileWatchDebounce):
	}
}
