package main

import (
	"context"
	_ "embed"
	"encoding/json"
	"flag"
	"io"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/librescoot/data-server/client"
)

var (
	version = "dev"
	dataDir string
	addr    string
)

//go:embed ui.html
var uiHTML []byte

func init() {
	flag.StringVar(&dataDir, "data", "/data", "base directory to serve")
	flag.StringVar(&addr, "addr", ":8080", "listen address (trusted interfaces only)")
}

func serverHeader(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Server", "librescoot-data-server/"+version)
		next(w, r)
	}
}

func main() {
	flag.Parse()
	if os.Getenv("JOURNAL_STREAM") != "" {
		log.SetFlags(0)
	} else {
		log.SetFlags(log.Ldate | log.Ltime | log.Lmicroseconds)
	}
	log.Printf("data-server %s serving %s on trusted interfaces (address: %s)", version, dataDir, addr)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	mux := http.NewServeMux()
	mux.HandleFunc("/", serverHeader(handle))
	if err := serveTrusted(ctx, addr, mux); err != nil {
		log.Fatal(err)
	}
}

func safePath(base, urlPath string) (string, bool) {
	result := filepath.Join(base, filepath.Clean("/"+urlPath))
	rel, err := filepath.Rel(base, result)
	if err != nil || rel == ".." || strings.HasPrefix(rel, "../") {
		return "", false
	}
	return result, true
}

func handle(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet, http.MethodHead:
		if r.Method == http.MethodHead && r.Header.Get(client.HeaderUploadID) != "" {
			handleResumableHead(w, r)
			return
		}
		handleGet(w, r)
	case http.MethodPut, http.MethodPost, http.MethodPatch:
		if r.Method == http.MethodPut && r.Header.Get(client.HeaderUploadID) != "" {
			handleResumablePut(w, r)
			return
		}
		handleWrite(w, r)
	case http.MethodDelete:
		handleDelete(w, r)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func handleGet(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/" {
		if strings.Contains(r.Header.Get("Accept"), "text/html") {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.Write(uiHTML)
			return
		}
		serveJSONListing(w)
		return
	}

	http.FileServer(http.Dir(dataDir)).ServeHTTP(w, r)
}

type fileEntry struct {
	Name string `json:"name"`
	Size int64  `json:"size"`
	Dir  bool   `json:"dir,omitempty"`
}

func serveJSONListing(w http.ResponseWriter) {
	entries, err := os.ReadDir(dataDir)
	if err != nil {
		http.Error(w, "readdir failed", http.StatusInternalServerError)
		return
	}
	result := make([]fileEntry, 0, len(entries))
	for _, e := range entries {
		info, err := e.Info()
		if err != nil {
			continue
		}
		result = append(result, fileEntry{
			Name: e.Name(),
			Size: info.Size(),
			Dir:  e.IsDir(),
		})
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(result)
}

func handleWrite(w http.ResponseWriter, r *http.Request) {
	fpath, ok := safePath(dataDir, r.URL.Path)
	if !ok || fpath == dataDir {
		http.Error(w, "invalid path", http.StatusBadRequest)
		return
	}
	if err := os.MkdirAll(filepath.Dir(fpath), 0755); err != nil {
		http.Error(w, "mkdir failed", http.StatusInternalServerError)
		return
	}
	f, err := os.CreateTemp(filepath.Dir(fpath), ".upload-*")
	if err != nil {
		http.Error(w, "create failed", http.StatusInternalServerError)
		return
	}
	tmp := f.Name()
	if _, err := io.Copy(f, r.Body); err != nil {
		f.Close()
		os.Remove(tmp)
		http.Error(w, "write failed", http.StatusInternalServerError)
		return
	}
	if err := f.Sync(); err != nil {
		f.Close()
		os.Remove(tmp)
		http.Error(w, "sync failed", http.StatusInternalServerError)
		return
	}
	f.Close()
	if err := os.Rename(tmp, fpath); err != nil {
		os.Remove(tmp)
		http.Error(w, "rename failed", http.StatusInternalServerError)
		return
	}
	if dir, err := os.Open(filepath.Dir(fpath)); err == nil {
		dir.Sync()
		dir.Close()
	} else {
		log.Printf("warn: dir sync failed for %s: %v", fpath, err)
	}
	w.WriteHeader(http.StatusOK)
}

func handleDelete(w http.ResponseWriter, r *http.Request) {
	fpath, ok := safePath(dataDir, r.URL.Path)
	if !ok || fpath == dataDir {
		http.Error(w, "invalid path", http.StatusBadRequest)
		return
	}
	unlock := lockPath(fpath)
	defer unlock()
	part, _ := uploadPaths(fpath)
	_, partErr := os.Stat(part)
	if err := discardUpload(fpath); err != nil {
		http.Error(w, "delete failed", http.StatusInternalServerError)
		return
	}
	if err := os.Remove(fpath); err != nil && !(os.IsNotExist(err) && partErr == nil) {
		if os.IsNotExist(err) {
			http.NotFound(w, r)
		} else {
			http.Error(w, "delete failed", http.StatusInternalServerError)
		}
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
