package main

import (
	"compress/gzip"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"image"
	"image/jpeg"
	_ "image/gif"
	_ "image/png"
	"io"
	"io/fs"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/disintegration/imaging"
	"github.com/rwcarlsen/goexif/exif"
	_ "golang.org/x/image/bmp"
	_ "golang.org/x/image/webp"
)

//go:embed static
var staticFiles embed.FS

// ── types ─────────────────────────────────────────────────────────────────────

type MediaFile struct {
	Name    string `json:"name"`
	Path    string `json:"path"`
	Thumb   string `json:"thumb"`
	LQIP    string `json:"lqip"`
	Type    string `json:"type"`
	Size    int64  `json:"size"`
	ModTime int64  `json:"mod"`
	Date    int64  `json:"date"` // EXIF capture date if available, else ModTime (unix ms)
}

type TrashItem struct {
	Name    string `json:"name"`
	File    string `json:"file"` // trash filename
	Size    int64  `json:"size"`
	ModTime int64  `json:"mod"`
}

// ── config ────────────────────────────────────────────────────────────────────

var (
	mediaDir   string
	thumbDir   string
	password   string
	hasFFmpeg  bool
	imageExts  = map[string]bool{
		".jpg": true, ".jpeg": true, ".png": true,
		".gif": true, ".webp": true, ".bmp": true,
	}
	videoExts = map[string]bool{
		".mp4": true, ".mov": true, ".avi": true,
		".mkv": true, ".webm": true, ".m4v": true,
		".3gp": true,
	}
	thumbSupported = map[string]bool{
		".jpg": true, ".jpeg": true, ".png": true,
		".gif": true, ".webp": true, ".bmp": true,
	}
)

const trashFolderName = ".trash"

// ── sessions ──────────────────────────────────────────────────────────────────
// Stateless HMAC-signed tokens. The signing secret is persisted to disk so
// sessions survive container restarts (no in-memory session map to lose).

const sessionTTL = 90 * 24 * time.Hour // 90 days

var sessionSecret []byte

// loadOrCreateSecret reads a persistent random secret, creating it on first run.
func loadOrCreateSecret() {
	path := filepath.Join(thumbDir, ".session_secret")
	if data, err := os.ReadFile(path); err == nil && len(data) >= 32 {
		sessionSecret = data
		return
	}
	sessionSecret = make([]byte, 48)
	rand.Read(sessionSecret)
	if err := os.WriteFile(path, sessionSecret, 0600); err != nil {
		log.Printf("warning: could not persist session secret: %v", err)
	}
}

// newSession returns a signed token "<expiryUnix>.<hexHMAC>".
func newSession() string {
	exp := time.Now().Add(sessionTTL).Unix()
	payload := fmt.Sprintf("%d", exp)
	mac := hmac.New(sha256.New, sessionSecret)
	mac.Write([]byte(payload))
	sig := hex.EncodeToString(mac.Sum(nil))
	return payload + "." + sig
}

// validSession verifies signature and expiry in constant time.
func validSession(tok string) bool {
	dot := strings.IndexByte(tok, '.')
	if dot <= 0 {
		return false
	}
	payload, sig := tok[:dot], tok[dot+1:]
	mac := hmac.New(sha256.New, sessionSecret)
	mac.Write([]byte(payload))
	want := hex.EncodeToString(mac.Sum(nil))
	if subtle.ConstantTimeCompare([]byte(sig), []byte(want)) != 1 {
		return false
	}
	var exp int64
	if _, err := fmt.Sscanf(payload, "%d", &exp); err != nil {
		return false
	}
	return time.Now().Unix() < exp
}

func authEnabled() bool { return password != "" }

// authMiddleware protects everything except the login page and PWA essentials.
func authMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !authEnabled() {
			next.ServeHTTP(w, r)
			return
		}
		p := r.URL.Path
		// public paths (needed before/for login)
		if p == "/login" || p == "/login.html" || p == "/manifest.json" || p == "/sw.js" {
			next.ServeHTTP(w, r)
			return
		}
		c, err := r.Cookie("session")
		if err == nil && validSession(c.Value) {
			next.ServeHTTP(w, r)
			return
		}
		// API requests get 401; page requests redirect to login
		if strings.HasPrefix(p, "/api/") || strings.HasPrefix(p, "/delete/") {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		http.Redirect(w, r, "/login.html", http.StatusFound)
	})
}

func loginHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		Password string `json:"password"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	// constant-time compare to avoid timing attacks
	if subtle.ConstantTimeCompare([]byte(req.Password), []byte(password)) != 1 {
		time.Sleep(500 * time.Millisecond) // slow down brute force
		http.Error(w, "senha incorreta", http.StatusUnauthorized)
		return
	}
	tok := newSession()
	http.SetCookie(w, &http.Cookie{
		Name:     "session",
		Value:    tok,
		Path:     "/",
		HttpOnly: true,
		Secure:   true,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   90 * 24 * 3600, // 90 days
	})
	w.WriteHeader(http.StatusNoContent)
}

func logoutHandler(w http.ResponseWriter, r *http.Request) {
	// stateless tokens: just clear the cookie (token expires on its own)
	http.SetCookie(w, &http.Cookie{Name: "session", Value: "", Path: "/", MaxAge: -1})
	w.WriteHeader(http.StatusNoContent)
}

// authConfigHandler tells the client whether auth is on (to hide/show logout).
func authConfigHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]bool{"authEnabled": authEnabled()})
}

// ── in-memory file cache ───────────────────────────────────────────────────────

var (
	fileCache      []MediaFile
	fileCacheMu    sync.RWMutex
	fileCacheOnce  sync.Once
	fileCacheReady = make(chan struct{})
)

func scanFiles() []MediaFile {
	var files []MediaFile
	_ = filepath.WalkDir(mediaDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			// skip the trash folder
			if d.Name() == trashFolderName {
				return filepath.SkipDir
			}
			return nil
		}
		ext := strings.ToLower(filepath.Ext(d.Name()))
		var t string
		if imageExts[ext] {
			t = "image"
		} else if videoExts[ext] {
			t = "video"
		} else {
			return nil
		}
		info, err := d.Info()
		if err != nil || info == nil {
			// file vanished mid-walk (e.g. deleted/moved during a concurrent
			// batch-delete) — skip it instead of dereferencing nil info
			return nil
		}
		rel, _ := filepath.Rel(mediaDir, path)
		rel = filepath.ToSlash(rel)

		modMs := info.ModTime().UnixMilli()
		mf := MediaFile{
			Name:    d.Name(),
			Path:    "/media/" + rel,
			Type:    t,
			Size:    info.Size(),
			ModTime: modMs,
			Date:    modMs, // default; overridden by cached EXIF date below
		}

		// use cached EXIF capture date if available
		if cached := loadDate(path); cached > 0 {
			mf.Date = cached
		}

		// images and videos (if ffmpeg present) get generated thumbnails.
		// NOTE: LQIP is intentionally NOT embedded here — reading thousands of
		// tiny LQIP files from the HDD on every scan made startup take minutes.
		// The thumbnail fade-in already gives a smooth load.
		if (t == "image" && thumbSupported[ext]) || (t == "video" && hasFFmpeg) {
			mf.Thumb = "/thumb/" + rel
		} else {
			mf.Thumb = "/media/" + rel
		}

		files = append(files, mf)
		return nil
	})
	if files == nil {
		files = []MediaFile{}
	}
	sort.Slice(files, func(i, j int) bool { return files[i].Date > files[j].Date })
	return files
}

// ── persistent index ───────────────────────────────────────────────────────────
// A JSON snapshot of the file list, stored on disk (in the cache dir = HDD).
// Loading it on startup is a single sequential read (instant) instead of a
// 23s WalkDir over 20k files. The real scan then runs in the background to
// refresh it — so cold starts never block again.

func indexPath() string { return filepath.Join(thumbDir, "index.json") }

func saveIndex(files []MediaFile) {
	tmp := indexPath() + ".tmp"
	f, err := os.Create(tmp)
	if err != nil {
		return
	}
	if err := json.NewEncoder(f).Encode(files); err != nil {
		f.Close()
		os.Remove(tmp)
		return
	}
	f.Close()
	os.Rename(tmp, indexPath())
}

func loadIndex() ([]MediaFile, bool) {
	f, err := os.Open(indexPath())
	if err != nil {
		return nil, false
	}
	defer f.Close()
	var files []MediaFile
	if err := json.NewDecoder(f).Decode(&files); err != nil || len(files) == 0 {
		return nil, false
	}
	return files, true
}

func setCache(files []MediaFile) {
	fileCacheMu.Lock()
	fileCache = files
	fileCacheMu.Unlock()
	fileCacheOnce.Do(func() { close(fileCacheReady) })
}

func startScanner() {
	go func() {
		// 1. Instant cold start: serve the persisted index immediately if present.
		if cached, ok := loadIndex(); ok {
			setCache(cached)
			log.Printf("loaded index: %d files (instant)", len(cached))
		}

		// 2. Fresh scan in the background (also unblocks first-ever startup).
		log.Println("scanning…")
		files := scanFiles()
		setCache(files)
		saveIndex(files)
		log.Printf("scan done: %d files", len(files))

		// 3. Periodic rescan. Default 30min. Set RESCAN_MINUTES=0 to disable.
		mins := 30
		if v := os.Getenv("RESCAN_MINUTES"); v != "" {
			fmt.Sscanf(v, "%d", &mins)
		}
		if mins <= 0 {
			log.Println("periodic rescan disabled")
			return
		}
		for range time.Tick(time.Duration(mins) * time.Minute) {
			files = scanFiles()
			setCache(files)
			saveIndex(files)
			log.Printf("scan refresh: %d files", len(files))
		}
	}()
}

// ── thumbnail generation ───────────────────────────────────────────────────────

func thumbCachePath(mediaPath string) string {
	h := sha256.Sum256([]byte(mediaPath))
	return filepath.Join(thumbDir, fmt.Sprintf("%x.jpg", h))
}

func lqipCachePath(mediaPath string) string {
	h := sha256.Sum256([]byte(mediaPath))
	return filepath.Join(thumbDir, fmt.Sprintf("%x_lqip.jpg", h))
}

func loadLQIP(mediaPath string) (string, error) {
	data, err := os.ReadFile(lqipCachePath(mediaPath))
	if err != nil {
		return "", err
	}
	return "data:image/jpeg;base64," + base64.StdEncoding.EncodeToString(data), nil
}

// dateCachePath stores the resolved capture date (unix ms) as a sidecar.
func dateCachePath(mediaPath string) string {
	h := sha256.Sum256([]byte(mediaPath))
	return filepath.Join(thumbDir, fmt.Sprintf("%x_date.txt", h))
}

// loadDate returns the cached capture date (unix ms), or 0 if not yet computed.
func loadDate(mediaPath string) int64 {
	data, err := os.ReadFile(dateCachePath(mediaPath))
	if err != nil {
		return 0
	}
	var ms int64
	fmt.Sscanf(string(data), "%d", &ms)
	return ms
}

func saveDate(mediaPath string, ms int64) {
	os.WriteFile(dateCachePath(mediaPath), []byte(fmt.Sprintf("%d", ms)), 0644)
}

// extractExifDate reads DateTimeOriginal from an image file. Returns 0 on failure.
func extractExifDate(srcPath string) int64 {
	f, err := os.Open(srcPath)
	if err != nil {
		return 0
	}
	defer f.Close()
	x, err := exif.Decode(f)
	if err != nil {
		return 0
	}
	t, err := x.DateTime()
	if err != nil {
		return 0
	}
	return t.UnixMilli()
}

// extractVideoFrame uses ffmpeg to grab a representative frame as a temp JPEG.
// Uses a hard timeout so a bad/corrupt video can never hang a worker forever.
func extractVideoFrame(srcPath string) (string, error) {
	tmp, err := os.CreateTemp(thumbDir, "frame-*.jpg")
	if err != nil {
		return "", err
	}
	tmp.Close()
	tmpName := tmp.Name()

	run := func(args ...string) error {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		return exec.CommandContext(ctx, "ffmpeg", args...).Run()
	}

	// seek to 1s (fast seek before -i), grab 1 frame
	if err := run("-ss", "00:00:01", "-i", srcPath, "-frames:v", "1", "-q:v", "3", "-y", tmpName); err != nil {
		// retry at 0s for very short videos
		if err2 := run("-i", srcPath, "-frames:v", "1", "-q:v", "3", "-y", tmpName); err2 != nil {
			os.Remove(tmpName)
			return "", err
		}
	}
	return tmpName, nil
}

// generateThumbs creates the 400px thumbnail and 20px LQIP for image OR video.
func generateThumbs(srcPath string) error {
	ext := strings.ToLower(filepath.Ext(srcPath))
	decodePath := srcPath
	var cleanup string

	if videoExts[ext] {
		if !hasFFmpeg {
			return fmt.Errorf("no ffmpeg")
		}
		frame, err := extractVideoFrame(srcPath)
		if err != nil {
			return err
		}
		decodePath = frame
		cleanup = frame
	}
	if cleanup != "" {
		defer os.Remove(cleanup)
	}

	f, err := os.Open(decodePath)
	if err != nil {
		return err
	}
	defer f.Close()

	src, err := imaging.Decode(f, imaging.AutoOrientation(true))
	if err != nil {
		return err
	}

	thumb := imaging.Thumbnail(src, 400, 400, imaging.CatmullRom)
	if err := saveJPEG(thumb, thumbCachePath(srcPath), 82); err != nil {
		return err
	}

	// extract & cache EXIF capture date (images only; videos use mod time)
	if imageExts[ext] {
		if d := extractExifDate(srcPath); d > 0 {
			saveDate(srcPath, d)
		}
	}
	return nil
}

func saveJPEG(img image.Image, dst string, quality int) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0755); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(dst), "tmp-*")
	if err != nil {
		return err
	}
	tmpName := f.Name()
	if err := jpeg.Encode(f, img, &jpeg.Options{Quality: quality}); err != nil {
		f.Close()
		os.Remove(tmpName)
		return err
	}
	f.Close()
	return os.Rename(tmpName, dst)
}

var inflight sync.Map

// global limit on concurrent thumbnail generation. Configurable via GEN_WORKERS
// (default 3). More workers hide HDD/drvfs latency but raise peak RAM (a large
// JPEG decodes to ~200MB). Tune per environment: low for tight RAM, higher for
// native runs with plenty of memory.
var genSem = make(chan struct{}, genWorkers())

func genWorkers() int {
	n := 3
	if v := os.Getenv("GEN_WORKERS"); v != "" {
		if p, err := strconv.Atoi(v); err == nil && p > 0 {
			n = p
		}
	}
	return n
}

func ensureThumb(srcPath string) error {
	cachePath := thumbCachePath(srcPath)
	if _, err := os.Stat(cachePath); err == nil {
		return nil
	}
	ch := make(chan error, 1)
	actual, loaded := inflight.LoadOrStore(srcPath, ch)
	if loaded {
		return <-actual.(chan error)
	}
	defer inflight.Delete(srcPath)

	genSem <- struct{}{}
	defer func() { <-genSem }()

	// Hard timeout: a single slow/huge file can never block a worker forever.
	// The slot is freed even if the decode goroutine is still running, so the
	// queue keeps moving instead of "thumbnails never load".
	done := make(chan error, 1)
	go func() { done <- generateThumbs(srcPath) }()

	var err error
	select {
	case err = <-done:
	case <-time.After(30 * time.Second):
		err = fmt.Errorf("thumbnail generation timed out")
	}
	ch <- err
	return err
}

// ── path safety ───────────────────────────────────────────────────────────────

func safeJoin(rel string) (string, bool) {
	full := filepath.Join(mediaDir, rel)
	absRoot, _ := filepath.Abs(mediaDir)
	absFile, err := filepath.Abs(full)
	if err != nil || (!strings.HasPrefix(absFile, absRoot+string(os.PathSeparator)) && absFile != absRoot) {
		return "", false
	}
	return full, true
}

// ── handlers ──────────────────────────────────────────────────────────────────

func filesHandler(w http.ResponseWriter, r *http.Request) {
	<-fileCacheReady
	fileCacheMu.RLock()
	files := fileCache
	fileCacheMu.RUnlock()
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	json.NewEncoder(w).Encode(files)
}

func thumbHandler(w http.ResponseWriter, r *http.Request) {
	rel := strings.TrimPrefix(r.URL.Path, "/thumb/")
	srcPath, ok := safeJoin(rel)
	if !ok {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	if err := ensureThumb(srcPath); err != nil {
		http.Redirect(w, r, "/media/"+rel, http.StatusTemporaryRedirect)
		return
	}
	f, err := os.Open(thumbCachePath(srcPath))
	if err != nil {
		http.Redirect(w, r, "/media/"+rel, http.StatusTemporaryRedirect)
		return
	}
	defer f.Close()
	info, _ := f.Stat()
	w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	http.ServeContent(w, r, "thumb.jpg", info.ModTime(), f)
}

// gifVideoPath is the cached MP4 derived from a GIF.
func gifVideoPath(srcPath string) string {
	h := sha256.Sum256([]byte(srcPath))
	return filepath.Join(thumbDir, fmt.Sprintf("%x.mp4", h))
}

// transcodeGifToMp4 converts a GIF to a web/iOS-friendly looping MP4 (H.264).
// iOS Safari chokes on large animated GIFs (decodes every frame into memory);
// an MP4 streams via range requests and is a fraction of the size.
func transcodeGifToMp4(srcPath, dst string) error {
	if !hasFFmpeg {
		return fmt.Errorf("no ffmpeg")
	}
	tmp := dst + ".tmp.mp4"
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	// yuv420p + even dimensions = broad H.264/iOS compatibility; faststart for streaming
	err := exec.CommandContext(ctx, "ffmpeg",
		"-i", srcPath,
		"-movflags", "+faststart",
		"-pix_fmt", "yuv420p",
		"-vf", "scale=trunc(iw/2)*2:trunc(ih/2)*2",
		"-an", "-y", tmp,
	).Run()
	if err != nil {
		os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, dst)
}

func ensureGifVideo(srcPath string) (string, error) {
	dst := gifVideoPath(srcPath)
	if _, err := os.Stat(dst); err == nil {
		return dst, nil
	}
	key := "gifmp4:" + srcPath
	ch := make(chan error, 1)
	actual, loaded := inflight.LoadOrStore(key, ch)
	if loaded {
		if err := <-actual.(chan error); err != nil {
			return "", err
		}
		return dst, nil
	}
	defer inflight.Delete(key)

	genSem <- struct{}{}
	defer func() { <-genSem }()

	err := transcodeGifToMp4(srcPath, dst)
	ch <- err
	if err != nil {
		return "", err
	}
	return dst, nil
}

func gifVideoHandler(w http.ResponseWriter, r *http.Request) {
	rel := strings.TrimPrefix(r.URL.Path, "/gifvideo/")
	srcPath, ok := safeJoin(rel)
	if !ok || !strings.HasSuffix(strings.ToLower(srcPath), ".gif") {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	mp4, err := ensureGifVideo(srcPath)
	if err != nil {
		// fall back to the original GIF if transcoding fails
		http.Redirect(w, r, "/media/"+rel, http.StatusTemporaryRedirect)
		return
	}
	f, err := os.Open(mp4)
	if err != nil {
		http.Redirect(w, r, "/media/"+rel, http.StatusTemporaryRedirect)
		return
	}
	defer f.Close()
	info, _ := f.Stat()
	w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	w.Header().Set("Content-Type", "video/mp4")
	http.ServeContent(w, r, "anim.mp4", info.ModTime(), f)
}

func mediaHandler(w http.ResponseWriter, r *http.Request) {
	rel := strings.TrimPrefix(r.URL.Path, "/media/")
	full, ok := safeJoin(rel)
	if !ok {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	f, err := os.Open(full)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()
	info, _ := f.Stat()
	w.Header().Set("Cache-Control", "public, max-age=86400")
	http.ServeContent(w, r, info.Name(), info.ModTime(), f)
}

// ── trash ─────────────────────────────────────────────────────────────────────

func trashOne(rel string) error {
	full, ok := safeJoin(rel)
	if !ok {
		return fmt.Errorf("forbidden path")
	}
	ext := strings.ToLower(filepath.Ext(full))
	if !imageExts[ext] && !videoExts[ext] {
		return fmt.Errorf("not a media file")
	}
	trashDir := filepath.Join(mediaDir, trashFolderName)
	if err := os.MkdirAll(trashDir, 0755); err != nil {
		return err
	}
	dest := filepath.Join(trashDir, fmt.Sprintf("%d_%s", time.Now().UnixMilli(), filepath.Base(full)))
	if err := os.Rename(full, dest); err != nil {
		return err
	}
	os.Remove(thumbCachePath(full))
	os.Remove(lqipCachePath(full))
	return nil
}

func refreshCacheAsync() {
	go func() {
		files := scanFiles()
		setCache(files)
		saveIndex(files)
	}()
}

func deleteHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodDelete {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	rel := strings.TrimPrefix(r.URL.Path, "/delete/")
	if err := trashOne(rel); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	refreshCacheAsync()
	w.WriteHeader(http.StatusNoContent)
}

func batchDeleteHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		Paths []string `json:"paths"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	if len(req.Paths) == 0 || len(req.Paths) > 5000 {
		http.Error(w, "invalid count", http.StatusBadRequest)
		return
	}
	var failed []string
	deleted := 0
	for _, p := range req.Paths {
		rel := strings.TrimPrefix(p, "/media/")
		if err := trashOne(rel); err != nil {
			failed = append(failed, p)
		} else {
			deleted++
		}
	}
	refreshCacheAsync()
	log.Printf("batch trashed: %d ok, %d failed", deleted, len(failed))
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{"deleted": deleted, "failed": failed})
}

// list items in .trash/
func trashListHandler(w http.ResponseWriter, r *http.Request) {
	trashDir := filepath.Join(mediaDir, trashFolderName)
	entries, _ := os.ReadDir(trashDir)
	items := []TrashItem{}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		// strip "<ts>_" prefix for display
		name := e.Name()
		if idx := strings.IndexByte(name, '_'); idx > 0 {
			name = name[idx+1:]
		}
		items = append(items, TrashItem{
			Name:    name,
			File:    e.Name(),
			Size:    info.Size(),
			ModTime: info.ModTime().UnixMilli(),
		})
	}
	sort.Slice(items, func(i, j int) bool { return items[i].ModTime > items[j].ModTime })
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(items)
}

func trashRestoreHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		File string `json:"file"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.File == "" {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	// sanitize: only a bare filename, no path separators
	if strings.ContainsAny(req.File, "/\\") {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	src := filepath.Join(mediaDir, trashFolderName, req.File)
	// restore name = strip "<ts>_" prefix
	name := req.File
	if idx := strings.IndexByte(name, '_'); idx > 0 {
		name = name[idx+1:]
	}
	dest := filepath.Join(mediaDir, name)
	// avoid overwrite
	if _, err := os.Stat(dest); err == nil {
		dest = filepath.Join(mediaDir, fmt.Sprintf("restored_%d_%s", time.Now().UnixMilli(), name))
	}
	if err := os.Rename(src, dest); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	refreshCacheAsync()
	w.WriteHeader(http.StatusNoContent)
}

func trashEmptyHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	trashDir := filepath.Join(mediaDir, trashFolderName)
	entries, _ := os.ReadDir(trashDir)
	removed := 0
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		if err := os.Remove(filepath.Join(trashDir, e.Name())); err == nil {
			removed++
		}
	}
	log.Printf("trash emptied: %d files permanently deleted", removed)
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]int{"removed": removed})
}

// ── gzip middleware ───────────────────────────────────────────────────────────

type gzipWriter struct {
	http.ResponseWriter
	io.Writer
}

func (g *gzipWriter) Write(b []byte) (int, error) { return g.Writer.Write(b) }
func (g *gzipWriter) Flush() {
	g.Writer.(*gzip.Writer).Flush()
	if f, ok := g.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func withGzip(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/media/") ||
			strings.HasPrefix(r.URL.Path, "/thumb/") ||
			strings.HasPrefix(r.URL.Path, "/gifvideo/") ||
			!strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
			next.ServeHTTP(w, r)
			return
		}
		gz, err := gzip.NewWriterLevel(w, gzip.BestSpeed)
		if err != nil {
			next.ServeHTTP(w, r)
			return
		}
		defer gz.Close()
		w.Header().Set("Content-Encoding", "gzip")
		w.Header().Del("Content-Length")
		w.Header().Add("Vary", "Accept-Encoding")
		next.ServeHTTP(&gzipWriter{ResponseWriter: w, Writer: gz}, r)
	})
}

// ── background thumbnail generation ────────────────────────────────────────────

// backgroundThumbGen pre-generates missing thumbnails. OFF by default because it
// hammers disk/CPU for thousands of files. Enable with PREGEN_THUMBS=1.
// When on, it runs gently: one file at a time with a small pause, so it never
// spikes the SSD/CPU to 100%.
func backgroundThumbGen() {
	if os.Getenv("PREGEN_THUMBS") != "1" {
		log.Println("background thumb pre-gen disabled (thumbnails generate on demand). Set PREGEN_THUMBS=1 to pre-generate gently.")
		return
	}

	<-fileCacheReady
	fileCacheMu.RLock()
	files := fileCache
	fileCacheMu.RUnlock()

	// collect what's missing
	var todo []string
	for _, f := range files {
		if f.Thumb == f.Path {
			continue
		}
		srcPath := filepath.Join(mediaDir, strings.TrimPrefix(f.Path, "/media/"))
		if _, err := os.Stat(thumbCachePath(srcPath)); err == nil {
			continue
		}
		todo = append(todo, srcPath)
	}
	if len(todo) == 0 {
		return
	}
	log.Printf("pre-generating %d missing thumbnails in background…", len(todo))

	// run through the same concurrency limiter as on-demand requests, so the two
	// never oversubscribe the disk together. Workers come from GEN_WORKERS.
	var wg sync.WaitGroup
	var done int64
	for _, p := range todo {
		wg.Add(1)
		genSem <- struct{}{}
		go func(src string) {
			defer wg.Done()
			defer func() { <-genSem }()
			generateThumbs(src)
			atomic.AddInt64(&done, 1)
		}(p)
	}
	wg.Wait()
	log.Printf("background thumb pre-gen done: %d thumbnails", atomic.LoadInt64(&done))

	files = scanFiles()
	setCache(files)
	saveIndex(files)
}

// ── main ──────────────────────────────────────────────────────────────────────

func main() {
	mediaDir = os.Getenv("MEDIA_DIR")
	if mediaDir == "" {
		mediaDir = "/media"
	}
	thumbDir = os.Getenv("THUMB_DIR")
	if thumbDir == "" {
		thumbDir = "/tmp/thumbs"
	}
	password = os.Getenv("APP_PASSWORD")
	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}

	if _, err := exec.LookPath("ffmpeg"); err == nil {
		hasFFmpeg = true
		log.Println("ffmpeg found → video thumbnails enabled")
	} else {
		log.Println("ffmpeg NOT found → videos use generic icon")
	}

	if authEnabled() {
		log.Println("auth ENABLED (APP_PASSWORD set)")
	} else {
		log.Println("WARNING: auth DISABLED — set APP_PASSWORD to protect your media")
	}

	if err := os.MkdirAll(thumbDir, 0755); err != nil {
		log.Fatalf("cannot create thumb dir: %v", err)
	}

	loadOrCreateSecret()

	startScanner()
	go backgroundThumbGen()

	staticFS, _ := fs.Sub(staticFiles, "static")
	mux := http.NewServeMux()
	mux.Handle("/", http.FileServer(http.FS(staticFS)))
	mux.HandleFunc("/api/auth-config", authConfigHandler)
	mux.HandleFunc("/login", loginHandler)
	mux.HandleFunc("/logout", logoutHandler)
	mux.HandleFunc("/api/files", filesHandler)
	mux.HandleFunc("/api/batch-delete", batchDeleteHandler)
	mux.HandleFunc("/api/trash", trashListHandler)
	mux.HandleFunc("/api/trash/restore", trashRestoreHandler)
	mux.HandleFunc("/api/trash/empty", trashEmptyHandler)
	mux.HandleFunc("/delete/", deleteHandler)
	mux.HandleFunc("/media/", mediaHandler)
	mux.HandleFunc("/thumb/", thumbHandler)
	mux.HandleFunc("/gifvideo/", gifVideoHandler)

	srv := &http.Server{
		Addr:        ":" + port,
		Handler:     authMiddleware(withGzip(mux)),
		ReadTimeout: 30 * time.Second,
	}
	log.Printf("listening on :%s → %s", port, mediaDir)
	log.Fatal(srv.ListenAndServe())
}
