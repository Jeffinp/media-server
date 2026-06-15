package main

import (
	"embed"
	"encoding/json"
	"io/fs"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

//go:embed static
var staticFiles embed.FS

type MediaFile struct {
	Name string `json:"name"`
	Path string `json:"path"`
	Type string `json:"type"`
	Size int64  `json:"size"`
}

var (
	mediaDir  string
	imageExts = map[string]bool{
		".jpg": true, ".jpeg": true, ".png": true,
		".gif": true, ".webp": true, ".heic": true,
		".heif": true, ".avif": true, ".bmp": true,
	}
	videoExts = map[string]bool{
		".mp4": true, ".mov": true, ".avi": true,
		".mkv": true, ".webm": true, ".m4v": true,
		".3gp": true,
	}
)

func detectType(ext string) string {
	e := strings.ToLower(ext)
	if imageExts[e] {
		return "image"
	}
	if videoExts[e] {
		return "video"
	}
	return ""
}

func filesHandler(w http.ResponseWriter, r *http.Request) {
	var files []MediaFile

	_ = filepath.WalkDir(mediaDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		t := detectType(filepath.Ext(d.Name()))
		if t == "" {
			return nil
		}
		info, _ := d.Info()
		rel, _ := filepath.Rel(mediaDir, path)
		files = append(files, MediaFile{
			Name: d.Name(),
			Path: "/media/" + filepath.ToSlash(rel),
			Type: t,
			Size: info.Size(),
		})
		return nil
	})

	if files == nil {
		files = []MediaFile{}
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(files)
}

func mediaHandler(w http.ResponseWriter, r *http.Request) {
	rel := strings.TrimPrefix(r.URL.Path, "/media/")
	full := filepath.Join(mediaDir, rel)

	// prevent path traversal
	absRoot, _ := filepath.Abs(mediaDir)
	absFile, err := filepath.Abs(full)
	if err != nil || !strings.HasPrefix(absFile, absRoot+string(os.PathSeparator)) && absFile != absRoot {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}

	f, err := os.Open(full)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}

	// ServeContent handles Range requests, ETags, and Content-Type automatically
	http.ServeContent(w, r, info.Name(), info.ModTime(), f)
}

func main() {
	mediaDir = os.Getenv("MEDIA_DIR")
	if mediaDir == "" {
		mediaDir = "/media"
	}

	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}

	staticFS, _ := fs.Sub(staticFiles, "static")

	mux := http.NewServeMux()
	mux.Handle("/", http.FileServer(http.FS(staticFS)))
	mux.HandleFunc("/api/files", filesHandler)
	mux.HandleFunc("/media/", mediaHandler)

	srv := &http.Server{
		Addr:        ":" + port,
		Handler:     mux,
		ReadTimeout: 30 * time.Second,
		// WriteTimeout zero = sem timeout p/ streaming de mídia
	}

	log.Printf("serving %s on :%s", mediaDir, port)
	log.Fatal(srv.ListenAndServe())
}
