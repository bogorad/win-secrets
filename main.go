package main

import (
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/fsnotify/fsnotify"
	"github.com/winfsp/cgofuse/fuse"
)

// Populated at link time via -ldflags, with sane defaults for dev
var (
	Version = "dev"
	Commit  = "none"
	Date    = "unknown"
)

func init() {
	// Custom help that includes a one-paragraph intro and version
	flag.Usage = func() {
		fmt.Fprintf(flag.CommandLine.Output(),
			"win-secrets mounts values from a SOPS-encrypted YAML file as read-only files. It decrypts the file with sops in WSL and caches the result in memory.\n\n",
		)
		fmt.Fprintf(flag.CommandLine.Output(), "Version: %s (commit %s, date %s)\n\n", Version, Commit, Date)
		fmt.Fprintf(flag.CommandLine.Output(), "Usage:\n")
		flag.PrintDefaults()
	}
}

var ErrNotFound = errors.New("not found")

const (
	secretCacheTTL     = 5 * time.Minute
	cacheCleanupPeriod = 10 * time.Minute
	fileWatchDebounce  = 500 * time.Millisecond
)

type SopsFS struct {
	fuse.FileSystemBase
	loadSecrets   func() (map[string]any, error)
	secretsPath   string
	secretsTree   map[string]any
	secretsLoaded time.Time
	mu            sync.Mutex
	watcher       *fsnotify.Watcher
	stopWatch     chan struct{}
}

// NewSopsFS loads and watches the SOPS file for the mount.
func NewSopsFS(loadSecrets func() (map[string]any, error), secretsPath string) (*SopsFS, error) {
	fs := &SopsFS{
		loadSecrets: loadSecrets,
		secretsPath: secretsPath,
		stopWatch:   make(chan struct{}),
	}

	// Watch for changes that occur during the initial decrypt.
	if err := fs.startFileWatcher(); err != nil {
		log.Printf("[SopsFS] Warning: Failed to start file watcher: %v (continuing without auto-reload)", err)
	}
	if _, err := fs.getSecretsTree(false); err != nil {
		fs.StopWatcher()
		return nil, err
	}
	go fs.cacheCleanupLoop()

	return fs, nil
}

func (fs *SopsFS) cacheCleanupLoop() {
	ticker := time.NewTicker(cacheCleanupPeriod)
	defer ticker.Stop()

	for {
		select {
		case <-fs.stopWatch:
			return
		case <-ticker.C:
			fs.mu.Lock()
			if time.Since(fs.secretsLoaded) >= secretCacheTTL {
				fs.secretsTree = nil
			}
			fs.mu.Unlock()
		}
	}
}

// getSecretsTree serializes decrypts and returns an immutable snapshot.
func (fs *SopsFS) getSecretsTree(reload bool) (map[string]any, error) {
	fs.mu.Lock()
	defer fs.mu.Unlock()

	if !reload && fs.secretsTree != nil && time.Since(fs.secretsLoaded) < secretCacheTTL {
		return fs.secretsTree, nil
	}
	tree, err := fs.loadSecrets()
	if err != nil {
		return nil, err
	}

	fs.secretsTree = tree
	fs.secretsLoaded = time.Now()
	log.Printf("[SopsFS] Loaded %d top-level keys", len(tree))
	return tree, nil
}

// startFileWatcher initializes and starts the file watcher for the secrets file
func (fs *SopsFS) startFileWatcher() error {
	watcher, err := fsnotify.NewWatcher()
	if err != nil {
		return fmt.Errorf("create watcher: %w", err)
	}

	fs.watcher = watcher

	// Get absolute path for watching
	absPath, err := filepath.Abs(fs.secretsPath)
	if err != nil {
		fs.watcher.Close()
		return fmt.Errorf("get absolute path: %w", err)
	}

	// Watch the directory containing the file (works better on Windows)
	dir := filepath.Dir(absPath)
	if err := fs.watcher.Add(dir); err != nil {
		fs.watcher.Close()
		return fmt.Errorf("watch directory %s: %w", dir, err)
	}

	log.Printf("[FileWatcher] Watching %s for changes", absPath)
	go fs.fileWatchLoop(absPath)

	return nil
}

// fileWatchLoop monitors the secrets file for changes and reloads when detected
func (fs *SopsFS) fileWatchLoop(secretsPath string) {
	var debounceTimer *time.Timer

	for {
		select {
		case <-fs.stopWatch:
			if debounceTimer != nil {
				debounceTimer.Stop()
			}
			fs.watcher.Close()
			log.Printf("[FileWatcher] Stopped")
			return

		case event, ok := <-fs.watcher.Events:
			if !ok {
				return
			}

			// Check if the event is for our secrets file
			eventPath, _ := filepath.Abs(event.Name)
			if eventPath != secretsPath {
				continue
			}

			// Only react to Write and Create events (ignores Chmod, etc.)
			if event.Op&(fsnotify.Write|fsnotify.Create) == 0 {
				continue
			}

			log.Printf("[FileWatcher] Detected change: %s", event)

			// Debounce: reset timer on each event
			if debounceTimer != nil {
				debounceTimer.Stop()
			}

			debounceTimer = time.AfterFunc(fileWatchDebounce, func() {
				log.Printf("[FileWatcher] Reloading secrets file...")

				if _, err := fs.getSecretsTree(true); err != nil {
					log.Printf("[FileWatcher] Error reloading secrets: %v", err)
					return
				}

				log.Printf("[FileWatcher] Secrets reloaded successfully")
			})

		case err, ok := <-fs.watcher.Errors:
			if !ok {
				return
			}
			log.Printf("[FileWatcher] Error: %v", err)
		}
	}
}

// StopWatcher stops the file watcher (for cleanup)
func (fs *SopsFS) StopWatcher() {
	if fs.stopWatch != nil {
		close(fs.stopWatch)
	}
}

func (fs *SopsFS) lookupPath(path string) (any, int) {
	keyPath := parseSopsKeyPath(path)
	if keyPath == nil && path != "/secrets" {
		return nil, -fuse.ENOENT
	}
	tree, err := fs.getSecretsTree(false)
	if err != nil {
		log.Printf("[SopsFS] Error loading secrets: %v", err)
		return nil, -fuse.EIO
	}
	node, exists := navigateToPath(tree, keyPath)
	if !exists {
		return nil, -fuse.ENOENT
	}
	return node, 0
}

func (fs *SopsFS) Getattr(path string, stat *fuse.Stat_t, fh uint64) int {
	log.Printf("[Getattr] path=%s", path)

	if path == "/" {
		stat.Mode = fuse.S_IFDIR | 0555
		return 0
	}

	if path == "/secrets" {
		stat.Mode = fuse.S_IFDIR | 0555
		return 0
	}

	node, status := fs.lookupPath(path)
	if status != 0 {
		return status
	}

	if _, isMap := node.(map[string]interface{}); isMap {
		stat.Mode = fuse.S_IFDIR | 0555
		return 0
	}

	stat.Mode = fuse.S_IFREG | 0444
	stat.Size = 4096

	log.Printf("[Getattr] File %s exists, using default size", path)
	return 0
}

func (fs *SopsFS) Open(path string, flags int) (int, uint64) {
	log.Printf("[Open] path=%s flags=%d", path, flags)

	if !strings.HasPrefix(path, "/secrets/") {
		return -2, 0 // ENOENT
	}

	node, status := fs.lookupPath(path)
	if status != 0 {
		return status, 0
	}

	if _, isMap := node.(map[string]interface{}); isMap {
		return -21, 0 // EISDIR
	}

	return 0, 0
}

func (fs *SopsFS) Release(path string, fh uint64) int {
	log.Printf("[Release] path=%s fh=%d", path, fh)
	return 0
}

func (fs *SopsFS) Read(path string, buff []byte, ofst int64, fh uint64) int {
	log.Printf("[Read] path=%s offset=%d size=%d", path, ofst, len(buff))

	if !strings.HasPrefix(path, "/secrets/") {
		return -2 // ENOENT
	}

	secret, err := fs.readSecret(path)
	if err != nil {
		log.Printf("[Read] Error reading secret: %v", err)
		return -5 // EIO
	}

	data := []byte(secret)
	if ofst >= int64(len(data)) {
		return 0
	}

	n := copy(buff, data[ofst:])
	log.Printf("[Read] Returning %d bytes", n)
	return n
}

func (fs *SopsFS) Readdir(path string, fill func(name string, stat *fuse.Stat_t, ofst int64) bool, ofst int64, fh uint64) int {
	log.Printf("[Readdir] path=%s", path)

	fill(".", nil, 0)
	fill("..", nil, 0)

	if path == "/" {
		fill("secrets", &fuse.Stat_t{Mode: fuse.S_IFDIR | 0555}, 0)
		return 0
	}

	node, status := fs.lookupPath(path)
	if status != 0 {
		return status
	}

	m, ok := node.(map[string]interface{})
	if !ok {
		return -20 // ENOTDIR
	}

	for name, value := range m {
		var mode uint32
		if _, isMap := value.(map[string]interface{}); isMap {
			mode = fuse.S_IFDIR | 0555
		} else {
			mode = fuse.S_IFREG | 0444
		}
		fill(name, &fuse.Stat_t{Mode: mode}, 0)
	}

	return 0
}

func (fs *SopsFS) Opendir(path string) (int, uint64) {
	log.Printf("[Opendir] path=%s", path)

	if path == "/" || path == "/secrets" {
		return 0, 0
	}

	node, status := fs.lookupPath(path)
	if status != 0 {
		return status, 0
	}

	if _, isMap := node.(map[string]interface{}); !isMap {
		return -20, 0 // ENOTDIR
	}

	return 0, 0
}

func (fs *SopsFS) Releasedir(path string, fh uint64) int {
	log.Printf("[Releasedir] path=%s fh=%d", path, fh)
	return 0
}

func parseSopsKeyPath(filePath string) []string {
	parts := strings.Split(strings.TrimPrefix(filePath, "/"), "/")
	if len(parts) < 2 || parts[0] != "secrets" {
		return nil
	}

	keys := parts[1:]
	for i, k := range keys {
		keys[i] = strings.TrimSuffix(k, ".yaml")
		keys[i] = strings.TrimSuffix(keys[i], ".txt")
	}
	return keys
}

func (fs *SopsFS) readSecret(path string) (string, error) {
	keyPath := parseSopsKeyPath(path)
	if keyPath == nil {
		return "", ErrNotFound
	}

	tree, err := fs.getSecretsTree(false)
	if err != nil {
		return "", err
	}
	return extractKey(tree, keyPath)
}

// findLeafPath recursively finds the first leaf path in the structure
func findLeafPath(node any, currentPath *[]string) bool {
	switch v := node.(type) {
	case map[string]any:
		for key, value := range v {
			*currentPath = append(*currentPath, key)
			if findLeafPath(value, currentPath) {
				return true
			}
			*currentPath = (*currentPath)[:len(*currentPath)-1]
		}
		return false
	default:
		// Found a leaf
		return true
	}
}

func main() {
	wslDistro := flag.String("wsl-distro", "NixOS", "WSL distribution to run sops in")
	wslUser := flag.String("wsl-user", "chuck", "WSL user to run sops as")
	secretsPath := flag.String("secrets", "secrets.yaml", "Path to SOPS-encrypted YAML file")
	mountPoint := flag.String("mount", "/run", "Mount point")
	selfTest := flag.Bool("selftest", false, "Run a single decrypt self-test and exit")
	showVersion := flag.Bool("version", false, "Print version and exit")
	flag.Func("keyservice", "Deprecated and ignored", func(string) error {
		log.Print("-keyservice is deprecated and ignored. Decryption uses WSL.")
		return nil
	})
	flag.Parse()

	// Handle --version early
	if *showVersion {
		fmt.Printf("win-secrets %s (commit %s, date %s)\n", Version, Commit, Date)
		return
	}

	sopsClient, err := NewSopsClient(*wslDistro, *wslUser, *secretsPath)
	if err != nil {
		log.Fatalf("Failed to resolve secrets path in WSL: %v", err)
	}

	if *selfTest {
		tree, err := sopsClient.decrypt()
		if err != nil {
			log.Fatalf("[SelfTest] FAIL: %v", err)
		}

		var testPath []string
		if !findLeafPath(tree, &testPath) {
			log.Fatalf("[SelfTest] Could not find a suitable test key path")
		}

		val, err := extractKey(tree, testPath)
		if err != nil {
			log.Fatalf("[SelfTest] FAIL: %v", err)
		}
		log.Printf("[SelfTest] OK: %d bytes", len(val))
		return
	}

	log.Printf("Starting SOPS Secrets Filesystem Proxy")
	log.Printf("WSL distribution: %s, user: %s", *wslDistro, *wslUser)
	log.Printf("Secrets file: %s", *secretsPath)
	log.Printf("Mount point: %s", *mountPoint)

	fs, err := NewSopsFS(sopsClient.decrypt, *secretsPath)
	if err != nil {
		log.Fatalf("Failed to create filesystem: %v", err)
	}
	defer fs.StopWatcher()

	host := fuse.NewFileSystemHost(fs)
	host.SetCapReaddirPlus(true)

	go func() {
		sigChan := make(chan os.Signal, 1)
		signal.Notify(sigChan, syscall.SIGINT, syscall.SIGTERM)
		<-sigChan
		log.Println("Received shutdown signal, unmounting...")
		host.Unmount()
	}()

	log.Printf("Mounting filesystem at %s", *mountPoint)

	ret := host.Mount(*mountPoint, []string{"-o", "volname=SOPS Secrets"})
	if !ret {
		log.Fatal("Mount failed")
	}

	log.Println("Filesystem unmounted successfully")
}
