// =============================================================================
// app.go — Wails App struct with all methods exposed to the JS frontend.
// =============================================================================
//
// Every public (exported) method on *App is callable from JavaScript via:
//   await window.go.main.App.MethodName(args...)
//
// Wails automatically:
//   - Converts JS objects → Go structs (using the `json:` tags in types.go)
//   - Returns Go structs → JS objects (same serialisation)
//   - Runs each call in its own goroutine on the Go side
//
// The compression pipeline uses a background goroutine; JS polls GetProgress()
// every ~500ms to check progress and retrieve the final before/after report.
// This is the StartX / GetProgress / Cancel polling model.
//
// SKELETON NOTE: the methods below are stubs. They compile and return safe
// placeholder values so the UI can be wired end-to-end. The real logic lives
// in a later BUILD.md session — each method's doc comment states its future
// contract so callers can be written against it now.
// =============================================================================

package main

import (
	"context"
	"fmt"
	"os"
	"strings"
	"sync"

	// Wails runtime — used for native dialogs and OS integration.
	wailsRuntime "github.com/wailsapp/wails/v2/pkg/runtime"
)

// App is the Wails application struct. All exported methods on *App are
// exposed to the frontend JavaScript as window.go.main.App.MethodName().
type App struct {
	ctx context.Context // Wails context; available after startup().

	// mu guards the cached analysis below. Analysis runs on one goroutine and
	// GetImagePreview may run on another, so the shared package is protected.
	mu sync.Mutex

	// analyzed holds the most recently analysed package, kept in memory so
	// GetImagePreview can decode a thumbnail without re-reading the file.
	analyzed *PptxFile
}

// NewApp creates and returns a new App instance. Called from main.go.
func NewApp() *App {
	return &App{}
}

// startup is invoked by Wails after the window is created.
// The ctx allows calling Wails runtime APIs (file dialogs, events, etc.).
func (a *App) startup(ctx context.Context) {
	a.ctx = ctx
}

// =============================================================================
// SelectPptxFile — native "open file" dialog filtered to .pptx
// =============================================================================

// SelectPptxFile opens the native OS file picker filtered to PowerPoint files
// and returns the absolute path of the chosen .pptx, or an empty string if the
// user cancelled.
//
// It opens the native OS "open file" dialog via the Wails runtime.
func (a *App) SelectPptxFile() (string, error) {
	return wailsRuntime.OpenFileDialog(a.ctx, wailsRuntime.OpenDialogOptions{
		Title: "Select a PowerPoint file",
		Filters: []wailsRuntime.FileFilter{
			{DisplayName: "PowerPoint (*.pptx)", Pattern: "*.pptx"},
		},
	})
}

// =============================================================================
// AnalyzePptx — inventory the media parts (read-only)
// =============================================================================

// AnalyzePptx opens the .pptx at path (a ZIP archive) without modifying it,
// inventories every media part under ppt/media/, and returns an AnalysisResult
// describing each image and the estimated savings.
//
// It opens the archive, builds the relationship graph, inventories every media
// part, and computes an estimated post-compression size using the default
// (Balanced) options. The opened package is cached so GetImagePreview can serve
// thumbnails without re-reading the file. The source file is never modified.
func (a *App) AnalyzePptx(path string) AnalysisResult {
	p, err := OpenPptx(path)
	if err != nil {
		return AnalysisResult{Path: path, Media: []MediaInfo{}, Error: err.Error()}
	}
	if err := p.BuildRelsIndex(); err != nil {
		return AnalysisResult{Path: path, Media: []MediaInfo{}, Error: err.Error()}
	}

	opts := defaultAnalysisOptions()
	media := AnalyzeMedia(p, opts)

	// Aggregate media totals for the summary row, and note which parts are
	// videos so the composition can separate them from images.
	var totalMedia, totalEst int64
	var unused, videos int
	videoParts := map[string]bool{}
	for _, m := range media {
		totalMedia += m.Bytes
		totalEst += m.EstimatedBytes
		// "Unused" now means the image is placed nowhere (a true orphan OR a
		// stale relationship that no slide/layout/master actually uses), not
		// merely RefCount == 0. See usageLabel / MediaPlacement.
		if isUnusedUsage(m.Usage) {
			unused++
		}
		if m.IsVideo {
			videos++
			videoParts[m.PartName] = true
		}
	}

	// Embedded-font inventory (one row per family) and the on-disk composition
	// split. Every bucket is a stored (compressed) size, so image+video+font+
	// other reconciles to the file size on disk.
	fonts := embeddedFonts(p)
	imageBytes, videoBytes, fontBytes, otherBytes := fileComposition(p, videoParts)

	// Cache the package for subsequent preview requests.
	a.mu.Lock()
	a.analyzed = p
	a.mu.Unlock()

	return AnalysisResult{
		Path:             path,
		Media:            media,
		FileBytes:        fileSize(path),
		TotalBytes:       totalMedia,
		EstimatedBytes:   totalEst,
		UnusedCount:      unused,
		VideoCount:       videos,
		FfmpegAvailable:  ffmpegAvailable(),
		HasEmbeddedFonts: len(fonts) > 0,
		Fonts:            fonts,
		ImageBytes:       imageBytes,
		VideoBytes:       videoBytes,
		FontBytes:        fontBytes,
		OtherBytes:       otherBytes,
		// Non-fatal notices (currently: parts with a stale ZIP checksum). The
		// result itself is complete and usable; the frontend shows these above
		// the table rather than replacing it.
		Warnings: p.crcWarnings(),
	}
}

// =============================================================================
// StartCompression — launch the background compression job
// =============================================================================

// StartCompression launches compression for req in a background goroutine and
// returns immediately with {"status":"running"}. The frontend then polls
// GetProgress() until the state is "done", "cancelled" or "error".
//
// It resets the shared job state, creates a cancellable context (whose cancel
// func is stored in jobCancel), and launches the worker-pool pipeline in a
// background goroutine. It returns immediately; the frontend polls GetProgress.
// The output is <name>_compressed.pptx next to the source; the source is never
// touched.
func (a *App) StartCompression(req CompressionRequest) map[string]string {
	// Create a fresh cancellable context for this run and publish its cancel.
	ctx, cancel := context.WithCancel(context.Background())

	jobMutex.Lock()
	jobProgress = ProgressResult{State: "running"}
	jobCancel = cancel
	jobMutex.Unlock()

	// Run the pipeline on a background goroutine so this call returns at once.
	go runCompression(ctx, req)

	return map[string]string{"status": "running", "message": "Compression started"}
}

// =============================================================================
// GetProgress — poll the current job status
// =============================================================================

// GetProgress returns a snapshot of the running (or last) compression job.
// Called by the frontend on a timer while a job is active.
//
// FUTURE CONTRACT: return a copy of jobProgress under jobMutex.
func (a *App) GetProgress() ProgressResult {
	jobMutex.Lock()
	defer jobMutex.Unlock()
	return jobProgress
}

// =============================================================================
// CancelCompression — request early cancellation
// =============================================================================

// CancelCompression signals the running compression goroutine to stop early.
// Returns {"status":"cancelled"}.
//
// FUTURE CONTRACT: call jobCancel() under jobMutex if a job is running; the
// pipeline observes ctx.Done() between images and unwinds cleanly.
func (a *App) CancelCompression() map[string]string {
	jobMutex.Lock()
	if jobCancel != nil {
		jobCancel()
	}
	jobMutex.Unlock()
	return map[string]string{"status": "cancelled"}
}

// =============================================================================
// GetImagePreview — base64 thumbnail of a single media part
// =============================================================================

// GetImagePreview returns a base64-encoded thumbnail (no data: prefix) of the
// media part named partName, so the frontend can preview an image on demand.
// Returns an empty string if the part cannot be decoded.
//
// JS usage:
//
//	const b64 = await App.GetImagePreview(partName);
//	if (b64) img.src = "data:image/png;base64," + b64;
//
// It reads the part from the cached analysed package, decodes it, downscales it
// to a small thumbnail, and returns a base64-encoded JPEG (no data: prefix).
func (a *App) GetImagePreview(partName string) string {
	a.mu.Lock()
	p := a.analyzed
	a.mu.Unlock()
	if p == nil {
		return ""
	}

	e := p.entry(partName)
	if e == nil || !isRasterFormat(detectFormat(e.data)) {
		return "" // only raster parts have previews
	}
	if e.crcMismatch {
		// Same caution as the compression path: we do not decode bytes whose
		// checksum did not match. The frontend already skips the request for
		// these parts; this is the backstop.
		return ""
	}

	b64, err := thumbnailBase64(e.data, 160)
	if err != nil {
		return ""
	}
	return b64
}

// =============================================================================
// OpenOutputFolder — reveal the result in the OS file manager
// =============================================================================

// OpenOutputFolder reveals path in the OS file manager (Explorer on Windows,
// Finder on macOS). Called after a successful compression so the user can find
// the <name>_compressed.pptx.
//
// It asks the OS to reveal the file (or its containing folder) in the native
// file manager via the Wails browser-open runtime.
func (a *App) OpenOutputFolder(path string) error {
	if path == "" {
		return fmt.Errorf("no path to open")
	}
	// Open the containing directory. wailsRuntime.BrowserOpenURL hands the path
	// to the OS, which opens it in the default file manager. When path is itself
	// a directory (batch copy/replace modes return the scanned folder), open it
	// directly rather than its parent.
	dir := path
	if fi, err := os.Stat(path); err != nil || !fi.IsDir() {
		if i := strings.LastIndexAny(path, `/\`); i >= 0 {
			dir = path[:i]
		}
	}
	wailsRuntime.BrowserOpenURL(a.ctx, dir)
	return nil
}

// =============================================================================
// SelectFolder — native "choose folder" dialog (batch mode)
// =============================================================================

// SelectFolder opens the native OS directory picker and returns the absolute
// path of the chosen folder, or an empty string if the user cancelled. It backs
// the "Folder" mode where every .pptx in the folder is compressed together.
func (a *App) SelectFolder() (string, error) {
	return wailsRuntime.OpenDirectoryDialog(a.ctx, wailsRuntime.OpenDialogOptions{
		Title: "Select a folder of PowerPoint files",
	})
}

// =============================================================================
// ScanFolder — read-only inventory of the .pptx files in a folder
// =============================================================================

// ScanFolder inspects folder (top-level only, or recursively when recursive is
// true) without modifying anything and returns how many compressible .pptx files
// it found and their combined size. The frontend shows this preview — and the
// soft over-limit warning — before the user commits to a batch run.
func (a *App) ScanFolder(path string, recursive bool) FolderScanResult {
	return scanFolder(path, recursive)
}

// =============================================================================
// StartBatchCompression — launch the background batch job
// =============================================================================

// StartBatchCompression launches batch compression for req in a background
// goroutine and returns immediately with {"status":"running"}. The frontend then
// polls GetBatchProgress() until the state is "done", "cancelled" or "error".
// It shares jobCancel with the single-file job, so CancelCompression stops it.
func (a *App) StartBatchCompression(req BatchCompressionRequest) map[string]string {
	ctx, cancel := context.WithCancel(context.Background())

	jobMutex.Lock()
	batchProgress = BatchProgressResult{State: "running", OutputMode: req.OutputMode}
	jobCancel = cancel
	jobMutex.Unlock()

	go runBatchCompression(ctx, req)

	return map[string]string{"status": "running", "message": "Batch compression started"}
}

// =============================================================================
// GetBatchProgress — poll the current batch job status
// =============================================================================

// GetBatchProgress returns a snapshot of the running (or last) batch job. Called
// by the frontend on a timer while a batch is active.
func (a *App) GetBatchProgress() BatchProgressResult {
	jobMutex.Lock()
	defer jobMutex.Unlock()
	return batchProgress
}
