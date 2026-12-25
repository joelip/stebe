// Built-in visual proof renderer for Stebe builds:
//   1. Renders every exported `.fragment.html` in headless Chrome at exact device points -> `<stem>.html.png`
//   2. Measures exact per-pixel Catalyst-vs-HTML diff (both full-frame and below-status-bar content)
//   3. Emits `all_screens_contact_sheet.png` (every screen & state in one readable sheet)
//   4. Emits `parity_contact_sheet.png` (3-way Simulator | Catalyst | Chrome HTML calibration sheet)
//   5. Writes `visual_parity_report.json` alongside `render_manifest.json` so agents see real images & numbers.

package visualproof

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	_ "image/jpeg"
	"image/png"
	"math"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

type RenderManifestEntry struct {
	ScreenSiteID         string   `json:"screen_site_id"`
	StateID              string   `json:"state_id"`
	DeviceProfileID      string   `json:"device_profile_id"`
	Appearance           string   `json:"appearance"`
	DynamicTypeSize      string   `json:"dynamic_type_size"`
	ScenarioID           string   `json:"scenario_id"`
	FragmentHtmlPath     string   `json:"fragment_html_path"`
	ElementBoxesJsonPath string   `json:"element_boxes_json_path"`
	ReferencePngPath     string   `json:"reference_png_path"`
	MissingExpectedTexts []string `json:"missing_expected_texts"`
	HtmlByteCount        int      `json:"html_byte_count"`
	VectorTextCount      int      `json:"vector_text_count"`
	GpuFallbackSlices    int      `json:"gpu_fallback_slice_count"`
}

type ScreenParityResult struct {
	ScreenSiteID               string   `json:"screen_site_id"`
	StateID                    string   `json:"state_id"`
	DeviceProfileID            string   `json:"device_profile_id"`
	Appearance                 string   `json:"appearance"`
	DynamicTypeSize            string   `json:"dynamic_type_size"`
	ScenarioID                 string   `json:"scenario_id"`
	FragmentHtmlPath           string   `json:"fragment_html_path"`
	ReferencePngPath           string   `json:"reference_png_path"`
	BrowserHtmlPngPath         string   `json:"browser_html_png_path"`
	HtmlByteCount              int      `json:"html_byte_count"`
	VectorTextCount            int      `json:"vector_text_count"`
	MissingExpectedTexts       []string `json:"missing_expected_texts"`
	ContentAreaMeanAbsDiffPct  float64  `json:"content_area_mean_abs_diff_pct"`
	ContentAreaChangedPixelPct float64  `json:"content_area_changed_pixel_pct"`
	FullFrameMeanAbsDiffPct    float64  `json:"full_frame_mean_abs_diff_pct"`
	ErrorMessage               string   `json:"error_message,omitempty"`
}

type SimulatorReferenceSpec struct {
	Label          string
	FragmentPrefix string
	SimulatorPng   string
}

type VisualParityReport struct {
	GeneratedAtISO8601     string `json:"generated_at_iso8601"`
	RendersDirectory       string `json:"renders_directory"`
	ChromeExecutablePath   string `json:"chrome_executable_path"`
	AllScreensContactSheet string `json:"all_screens_contact_sheet"`
	ParityContactSheet     string `json:"parity_contact_sheet,omitempty"`
	// ScreenCount is the number of screenshots that Chrome really made.
	ScreenCount int `json:"screen_count"`
	// UnprovenVariantCount counts exported variants without a screenshot. The contact sheet shows one per state.
	UnprovenVariantCount  int                  `json:"unproven_variant_count"`
	AverageContentDiffPct float64              `json:"average_content_diff_pct"`
	MaxContentDiffPct     float64              `json:"max_content_diff_pct"`
	Screens               []ScreenParityResult `json:"screens"`
}

type Options struct {
	RendersDir          string
	ChromePath          string
	MaxWorkers          int
	FullMatrix          bool
	SimulatorReferences []SimulatorReferenceSpec
	// Browser is an already launched Chrome. When nil, one is launched for this call.
	Browser *Browser
}

var (
	widthAttrRe  = regexp.MustCompile(`data-width-pt="([0-9.]+)"`)
	heightAttrRe = regexp.MustCompile(`data-height-pt="([0-9.]+)"`)
)

func LocateChrome() string {
	candidates := []string{
		"/Applications/Google Chrome.app/Contents/MacOS/Google Chrome",
		"/Applications/Chromium.app/Contents/MacOS/Chromium",
		"/Applications/Brave Browser.app/Contents/MacOS/Brave Browser",
	}
	for _, p := range candidates {
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	if p, err := exec.LookPath("google-chrome"); err == nil {
		return p
	}
	if p, err := exec.LookPath("chromium"); err == nil {
		return p
	}
	return ""
}

func GenerateVisualProofs(ctx context.Context, opts Options) (*VisualParityReport, error) {
	if opts.ChromePath == "" {
		opts.ChromePath = LocateChrome()
	}
	if opts.ChromePath == "" {
		return nil, fmt.Errorf("headless Chrome not found for visual HTML proof rendering")
	}
	if opts.MaxWorkers <= 0 {
		opts.MaxWorkers = min(max(runtime.NumCPU()/2, 2), 8)
	}

	manifestPath := filepath.Join(opts.RendersDir, "render_manifest.json")
	rawManifest, err := os.ReadFile(manifestPath)
	if err != nil {
		return nil, fmt.Errorf("read render_manifest.json: %w", err)
	}
	var entries []RenderManifestEntry
	if err := json.Unmarshal(rawManifest, &entries); err != nil {
		return nil, fmt.Errorf("parse render_manifest.json: %w", err)
	}
	if len(entries) == 0 {
		return nil, fmt.Errorf("render_manifest.json contains 0 screens")
	}

	selectedEntries := selectEntriesForChromeProof(entries, opts.FullMatrix, opts.SimulatorReferences)

	browser := &browserSupervisor{chromePath: opts.ChromePath, current: opts.Browser}
	defer browser.close()

	results := make([]ScreenParityResult, len(selectedEntries))
	indexes := make(chan int, len(selectedEntries))
	for i := range selectedEntries {
		indexes <- i
	}
	close(indexes)
	var wg sync.WaitGroup
	for w := 0; w < min(opts.MaxWorkers, len(selectedEntries)); w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var tab *browserTab
			for i := range indexes {
				results[i] = renderAndDiffOne(ctx, browser, &tab, opts.RendersDir, selectedEntries[i])
			}
		}()
	}
	wg.Wait()

	screenshots := 0
	for _, r := range results {
		if r.ErrorMessage == "" {
			screenshots++
		}
	}
	if screenshots == 0 {
		return nil, fmt.Errorf("Chrome could not render any of %d screens: %s", len(results), results[0].ErrorMessage)
	}

	var sumDiff, maxDiff float64
	validCount := 0
	for _, r := range results {
		if r.ErrorMessage == "" && r.ReferencePngPath != "" {
			sumDiff += r.ContentAreaMeanAbsDiffPct
			if r.ContentAreaMeanAbsDiffPct > maxDiff {
				maxDiff = r.ContentAreaMeanAbsDiffPct
			}
			validCount++
		}
	}
	avgDiff := 0.0
	if validCount > 0 {
		avgDiff = round2(sumDiff / float64(validCount))
	}

	allSheetPath := filepath.Join(opts.RendersDir, "all_screens_contact_sheet.png")
	if err := buildAllScreensContactSheet(opts.RendersDir, results, allSheetPath); err != nil {
		return nil, fmt.Errorf("build all_screens_contact_sheet.png: %w", err)
	}

	paritySheetPath := ""
	if len(opts.SimulatorReferences) > 0 {
		paritySheetPath = filepath.Join(opts.RendersDir, "parity_contact_sheet.png")
		if err := buildThreeWayParitySheet(opts.RendersDir, results, opts.SimulatorReferences, paritySheetPath); err != nil {
			return nil, fmt.Errorf("build parity_contact_sheet.png: %w", err)
		}
	}

	report := &VisualParityReport{
		GeneratedAtISO8601:     time.Now().UTC().Format(time.RFC3339),
		RendersDirectory:       opts.RendersDir,
		ChromeExecutablePath:   opts.ChromePath,
		AllScreensContactSheet: filepath.Base(allSheetPath),
		ParityContactSheet:     filepath.Base(paritySheetPath),
		ScreenCount:            screenshots,
		AverageContentDiffPct:  avgDiff,
		MaxContentDiffPct:      round2(maxDiff),
		Screens:                results,
	}
	report.UnprovenVariantCount = len(entries) - screenshots
	if paritySheetPath == "" {
		report.ParityContactSheet = ""
	}

	reportBytes, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(opts.RendersDir, "visual_parity_report.json"), reportBytes, 0o644); err != nil {
		return nil, err
	}
	return report, nil
}

func renderAndDiffOne(
	ctx context.Context,
	browser *browserSupervisor,
	tab **browserTab,
	rendersDir string,
	entry RenderManifestEntry,
) ScreenParityResult {
	stem := strings.TrimSuffix(entry.FragmentHtmlPath, ".fragment.html")
	htmlPngName := stem + ".html.png"
	res := ScreenParityResult{
		ScreenSiteID:         entry.ScreenSiteID,
		StateID:              entry.StateID,
		DeviceProfileID:      entry.DeviceProfileID,
		Appearance:           entry.Appearance,
		DynamicTypeSize:      entry.DynamicTypeSize,
		ScenarioID:           entry.ScenarioID,
		FragmentHtmlPath:     entry.FragmentHtmlPath,
		ReferencePngPath:     entry.ReferencePngPath,
		BrowserHtmlPngPath:   htmlPngName,
		HtmlByteCount:        entry.HtmlByteCount,
		VectorTextCount:      entry.VectorTextCount,
		MissingExpectedTexts: entry.MissingExpectedTexts,
	}

	fragBytes, err := os.ReadFile(filepath.Join(rendersDir, entry.FragmentHtmlPath))
	if err != nil {
		res.ErrorMessage = fmt.Sprintf("read fragment: %v", err)
		return res
	}
	fragStr := string(fragBytes)
	widthPt, heightPt := extractFragmentDimensions(fragStr)

	absRendersDir, _ := filepath.Abs(rendersDir)
	baseHref := "file://" + filepath.ToSlash(absRendersDir) + "/"
	bg := "#ffffff"
	if entry.Appearance == "dark" {
		bg = "#000000"
	}
	doc := fmt.Sprintf(`<!doctype html><html><head><meta charset="utf-8"><base href="%s"><style>html,body{margin:0;padding:0;width:%dpx;height:%dpx;overflow:hidden;background:%s;-webkit-font-smoothing:antialiased;}</style></head><body>%s</body></html>`,
		baseHref, widthPt, heightPt, bg, fragStr)

	wrapHtmlPath := filepath.Join(absRendersDir, ".stebe-wrap-"+stem+".html")
	if err := os.WriteFile(wrapHtmlPath, []byte(doc), 0o644); err != nil {
		res.ErrorMessage = fmt.Sprintf("write temp html: %v", err)
		return res
	}
	defer os.Remove(wrapHtmlPath)

	outPngPath := filepath.Join(rendersDir, htmlPngName)

	// Render at 1.5x matching Catalyst's reference.png pixel dimensions (603x1311 for 402x874).
	// Placing the temporary wrapper inside absRendersDir + --allow-file-access-from-files ensures
	// CSS mask:url(assets/...) SF Symbols load identically under file:// and http://.
	pageURL := (&url.URL{Scheme: "file", Path: filepath.ToSlash(wrapHtmlPath)}).String()
	pngBytes, err := screenshotWithRetry(ctx, browser, tab, pageURL, widthPt, heightPt)
	if err == nil {
		err = os.WriteFile(outPngPath, pngBytes, 0o644)
	}
	if err != nil {
		res.ErrorMessage = fmt.Sprintf("chrome render failed: %v", err)
		return res
	}

	if entry.ReferencePngPath != "" {
		refImg, err1 := decodeImage(filepath.Join(rendersDir, entry.ReferencePngPath))
		htmlImg, _, err2 := image.Decode(bytes.NewReader(pngBytes))
		if err1 != nil || err2 != nil {
			res.ErrorMessage = fmt.Sprintf("decode png diff failed: ref=%v html=%v", err1, err2)
			return res
		}
		// Top 54pt is status bar (empty in Catalyst, authentic 9:41 SVG in HTML). Report both full and below-status-bar.
		statusBarFrac := 54.0 / float64(heightPt)
		fullMae, contentMae, contentChanged := computePixelDiff(refImg, htmlImg, statusBarFrac)
		res.FullFrameMeanAbsDiffPct = round2(fullMae)
		res.ContentAreaMeanAbsDiffPct = round2(contentMae)
		res.ContentAreaChangedPixelPct = round2(contentChanged)
	}
	return res
}

// screenshotWithRetry replaces the tab once if a page fails or hangs, and Chrome itself if it exited.
func screenshotWithRetry(ctx context.Context, browsers *browserSupervisor, tab **browserTab, url string, width, height int) (png []byte, err error) {
	for attempt := 0; attempt < 2; attempt++ {
		var browser *Browser
		if browser, err = browsers.get(); err != nil {
			return nil, err
		}
		if *tab != nil && (*tab).browser != browser {
			*tab = nil
		}
		pageCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		if *tab == nil {
			*tab, err = browser.newTab(pageCtx)
		}
		if err == nil {
			png, err = (*tab).screenshot(pageCtx, url, width, height)
		}
		cancel()
		if err == nil {
			return png, nil
		}
		if errors.Is(err, errBrowserClosed) {
			*tab = nil
			continue
		}
		if *tab != nil {
			(*tab).close()
			*tab = nil
		}
	}
	return nil, err
}

func extractFragmentDimensions(html string) (int, int) {
	w, h := 402, 874
	if m := widthAttrRe.FindStringSubmatch(html); len(m) == 2 {
		if f, err := strconv.ParseFloat(m[1], 64); err == nil && f > 50 {
			w = int(math.Round(f))
		}
	}
	if m := heightAttrRe.FindStringSubmatch(html); len(m) == 2 {
		if f, err := strconv.ParseFloat(m[1], 64); err == nil && f > 50 {
			h = int(math.Round(f))
		}
	}
	return w, h
}

func decodeImage(path string) (image.Image, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	img, _, err := image.Decode(f)
	return img, err
}

func computePixelDiff(a, b image.Image, skipTopFraction float64) (fullMaePct, contentMaePct, contentChangedPct float64) {
	ab := a.Bounds()
	bb := b.Bounds()
	w := ab.Dx()
	h := ab.Dy()
	if w == 0 || h == 0 || bb.Dx() == 0 || bb.Dy() == 0 {
		return 100, 100, 100
	}
	ra, rb := toRGBA(a), toRGBA(b)
	skipY := int(math.Round(float64(h) * skipTopFraction))

	var fullSum, contentSum float64
	var fullPixels, contentPixels, contentChanged int64

	for y := 0; y < h; y++ {
		by := (y * bb.Dy()) / h
		for x := 0; x < w; x++ {
			bx := (x * bb.Dx()) / w
			p := ra.Pix[y*ra.Stride+x*4:]
			q := rb.Pix[by*rb.Stride+bx*4:]
			dr := math.Abs(float64(p[0]) - float64(q[0]))
			dg := math.Abs(float64(p[1]) - float64(q[1]))
			db := math.Abs(float64(p[2]) - float64(q[2]))
			avgCh := (dr + dg + db) / (3.0 * 255.0)
			fullSum += avgCh
			fullPixels++
			if y >= skipY {
				contentSum += avgCh
				contentPixels++
				if math.Max(dr, math.Max(dg, db)) > 14.0 {
					contentChanged++
				}
			}
		}
	}

	if fullPixels > 0 {
		fullMaePct = (fullSum / float64(fullPixels)) * 100.0
	}
	if contentPixels > 0 {
		contentMaePct = (contentSum / float64(contentPixels)) * 100.0
		contentChangedPct = (float64(contentChanged) / float64(contentPixels)) * 100.0
	}
	return fullMaePct, contentMaePct, contentChangedPct
}

func toRGBA(img image.Image) *image.RGBA {
	if rgba, ok := img.(*image.RGBA); ok && rgba.Rect.Min == (image.Point{}) {
		return rgba
	}
	out := image.NewRGBA(image.Rect(0, 0, img.Bounds().Dx(), img.Bounds().Dy()))
	draw.Draw(out, out.Rect, img, img.Bounds().Min, draw.Src)
	return out
}

func selectEntriesForChromeProof(
	entries []RenderManifestEntry,
	fullMatrix bool,
	simRefs []SimulatorReferenceSpec,
) []RenderManifestEntry {
	if fullMatrix || len(entries) <= 28 {
		return entries
	}
	var chosen []RenderManifestEntry
	chosenIdx := map[int]bool{}
	primarySite := entries[0].ScreenSiteID
	primaryState := entries[0].StateID
	primaryScenario := entries[0].ScenarioID

	// Every state gets one cell: its closest variant to the primary device, light, default text. An app can be
	// locked to dark mode, and a variant can be missing.
	bestVariant := map[string]int{}
	for idx, e := range entries {
		k := e.ScreenSiteID + "#" + e.StateID + "@" + e.ScenarioID
		if best, ok := bestVariant[k]; !ok || variantDistance(e) < variantDistance(entries[best]) {
			bestVariant[k] = idx
		}
	}
	for idx, e := range entries {
		dyn := e.DynamicTypeSize
		if dyn == "" {
			dyn = "default"
		}
		// 1. The best variant of every unique (screenSiteId, stateId, scenarioId)
		if bestVariant[e.ScreenSiteID+"#"+e.StateID+"@"+e.ScenarioID] == idx {
			chosenIdx[idx] = true
			chosen = append(chosen, e)
			continue
		}
		// 2. Representative Dark, second device, and AX1 Dynamic Type proofs on the entry screen
		if e.ScreenSiteID == primarySite && e.StateID == primaryState && e.ScenarioID == primaryScenario {
			isDarkSample := (isPrimaryDevice(e.DeviceProfileID) && e.Appearance == "dark" && dyn == "default")
			isOtherDeviceSample := (!isPrimaryDevice(e.DeviceProfileID) && e.Appearance == "light" && dyn == "default")
			isAxSample := (isPrimaryDevice(e.DeviceProfileID) && e.Appearance == "light" && dyn != "default")
			if isDarkSample || isOtherDeviceSample || isAxSample {
				chosenIdx[idx] = true
				chosen = append(chosen, e)
				continue
			}
		}
		// 3. Any explicit Simulator calibration prefix
		for _, spec := range simRefs {
			if strings.HasPrefix(e.FragmentHtmlPath, spec.FragmentPrefix) && !chosenIdx[idx] {
				chosenIdx[idx] = true
				chosen = append(chosen, e)
				break
			}
		}
	}
	if len(chosen) == 0 {
		return entries
	}
	return chosen
}

// isPrimaryDevice reports whether a build explored the app on this device.
func isPrimaryDevice(id string) bool { return id == "iphone-17-pro" || id == "ipad-pro-11" }

func variantDistance(e RenderManifestEntry) int {
	distance := 0
	if e.DynamicTypeSize != "" && e.DynamicTypeSize != "default" {
		distance += 4
	}
	if !isPrimaryDevice(e.DeviceProfileID) {
		distance += 2
	}
	if e.Appearance != "light" {
		distance++
	}
	return distance
}

func buildAllScreensContactSheet(rendersDir string, screens []ScreenParityResult, outPath string) error {
	selected := screens
	failed := 0
	for _, s := range screens {
		if s.ErrorMessage != "" {
			failed++
		}
	}

	cols := 4
	if len(selected) < cols {
		cols = len(selected)
	}
	rows := (len(selected) + cols - 1) / cols

	cellW := 300
	cellH := 652
	if len(selected) > 0 && strings.HasPrefix(selected[0].DeviceProfileID, "ipad") {
		cellW = 449
	}
	headerH := 52
	pad := 28
	titleBarH := 64

	canvasW := pad + cols*(cellW+pad)
	canvasH := titleBarH + pad + rows*(cellH+headerH+pad)

	canvas := image.NewRGBA(image.Rect(0, 0, canvasW, canvasH))
	draw.Draw(canvas, canvas.Bounds(), &image.Uniform{color.RGBA{244, 244, 246, 255}}, image.Point{}, draw.Src)

	title := fmt.Sprintf("STEBE COMPILED SCREEN CONTACT SHEET  |  %d CHROME HTML RENDERS", len(selected)-failed)
	if failed > 0 {
		title += fmt.Sprintf("  |  %d FAILED", failed)
	}
	drawText(canvas, pad, 22, title, 2, color.RGBA{24, 24, 28, 255})

	// Cells do not overlap, so they can be drawn concurrently.
	drawCell := func(idx int, s ScreenParityResult) {
		col := idx % cols
		row := idx / cols
		x := pad + col*(cellW+pad)
		y := titleBarH + pad + row*(cellH+headerH+pad)

		dynTag := ""
		if s.DynamicTypeSize != "" && s.DynamicTypeSize != "default" {
			dynTag = " AX1"
		}
		diffLabel := "unmeasured"
		if s.ReferencePngPath != "" {
			diffLabel = fmt.Sprintf("diff %.2f%%", s.ContentAreaMeanAbsDiffPct)
		}
		if s.ErrorMessage != "" {
			diffLabel = "FAILED"
		}
		label1 := fmt.Sprintf("%s #%s", s.ScreenSiteID, s.StateID)
		label2 := fmt.Sprintf("%s | %s %s%s | %s | %dKB", s.ScenarioID, shortDevice(s.DeviceProfileID), s.Appearance, dynTag, diffLabel, s.HtmlByteCount/1024)
		drawText(canvas, x, y+4, label1, 1, color.RGBA{20, 20, 24, 255})
		badgeColor := color.RGBA{22, 128, 60, 255}
		if s.ErrorMessage != "" {
			badgeColor = color.RGBA{190, 42, 36, 255}
		} else if s.ReferencePngPath == "" {
			badgeColor = color.RGBA{100, 108, 122, 255}
		} else if s.ContentAreaMeanAbsDiffPct > 3.5 || len(s.MissingExpectedTexts) > 0 {
			badgeColor = color.RGBA{190, 42, 36, 255}
		}
		drawText(canvas, x, y+24, label2, 1, badgeColor)
		drawRectBorder(canvas, x-1, y+headerH-1, cellW+2, cellH+2, color.RGBA{208, 210, 216, 255})
		if s.ErrorMessage != "" {
			drawText(canvas, x+12, y+headerH+24, "NO CHROME RENDER", 2, badgeColor)
			return
		}

		img, err := decodeImage(filepath.Join(rendersDir, s.BrowserHtmlPngPath))
		if err != nil {
			return
		}
		// Landscape renders keep their shape. The small rounding differences of the others are stretched away.
		w, h := cellW, cellH
		if b := img.Bounds(); b.Dx() > b.Dy() {
			h = cellW * b.Dy() / b.Dx()
		}
		top := y + headerH + (cellH-h)/2
		draw.Draw(canvas, image.Rect(x, top, x+w, top+h), resizeBilinear(img, w, h), image.Point{}, draw.Src)
	}
	var wg sync.WaitGroup
	for idx, s := range selected {
		wg.Add(1)
		go func() {
			defer wg.Done()
			drawCell(idx, s)
		}()
	}
	wg.Wait()

	return encodePng(outPath, canvas)
}

func buildThreeWayParitySheet(
	rendersDir string,
	screens []ScreenParityResult,
	specs []SimulatorReferenceSpec,
	outPath string,
) error {
	type matchedRow struct {
		spec   SimulatorReferenceSpec
		screen ScreenParityResult
	}
	var rows []matchedRow
	for _, spec := range specs {
		for _, s := range screens {
			if strings.HasPrefix(s.FragmentHtmlPath, spec.FragmentPrefix) && s.ErrorMessage == "" {
				rows = append(rows, matchedRow{spec: spec, screen: s})
				break
			}
		}
	}
	if len(rows) == 0 {
		return nil
	}

	cellW := 340
	cellH := 740
	pad := 28
	colGap := 24
	rowHeaderH := 42
	topBannerH := 72

	canvasW := pad*2 + 3*cellW + 2*colGap
	canvasH := topBannerH + len(rows)*(cellH+rowHeaderH+pad) + pad

	canvas := image.NewRGBA(image.Rect(0, 0, canvasW, canvasH))
	draw.Draw(canvas, canvas.Bounds(), &image.Uniform{color.RGBA{244, 244, 246, 255}}, image.Point{}, draw.Src)

	drawText(canvas, pad, 16, "3-WAY FIDELITY CALIBRATION: ORIGINAL SIMULATOR  |  WIRED CATALYST  |  BROWSER HTML", 2, color.RGBA{18, 18, 22, 255})
	colTitles := []string{"1. ORIGINAL IOS 27.2 SIMULATOR", "2. WIRED STEBE CATALYST", "3. BROWSER CHROME HTML"}
	for c, t := range colTitles {
		cx := pad + c*(cellW+colGap)
		drawText(canvas, cx, 48, t, 1, color.RGBA{72, 74, 82, 255})
	}

	for rIdx, row := range rows {
		ry := topBannerH + rIdx*(cellH+rowHeaderH+pad)
		simImg, errSim := decodeImage(row.spec.SimulatorPng)
		catImg, errCat := decodeImage(filepath.Join(rendersDir, row.screen.ReferencePngPath))
		htmlImg, errHtml := decodeImage(filepath.Join(rendersDir, row.screen.BrowserHtmlPngPath))

		header := fmt.Sprintf("%s   |   Catalyst vs HTML content MAE: %.2f%% (changed px: %.2f%%)   |   %dKB HTML   |   vecText: %d   |   missing: %d",
			strings.ToUpper(row.spec.Label),
			row.screen.ContentAreaMeanAbsDiffPct,
			row.screen.ContentAreaChangedPixelPct,
			row.screen.HtmlByteCount/1024,
			row.screen.VectorTextCount,
			len(row.screen.MissingExpectedTexts),
		)
		drawText(canvas, pad, ry+12, header, 1, color.RGBA{24, 24, 28, 255})

		imgs := []image.Image{simImg, catImg, htmlImg}
		errs := []error{errSim, errCat, errHtml}
		for c := 0; c < 3; c++ {
			cx := pad + c*(cellW+colGap)
			cy := ry + rowHeaderH
			drawRectBorder(canvas, cx-1, cy-1, cellW+2, cellH+2, color.RGBA{204, 206, 212, 255})
			if errs[c] == nil && imgs[c] != nil {
				scaled := resizeBilinear(imgs[c], cellW, cellH)
				draw.Draw(canvas, image.Rect(cx, cy, cx+cellW, cy+cellH), scaled, image.Point{}, draw.Src)
			}
		}
	}

	return encodePng(outPath, canvas)
}

func shortDevice(id string) string {
	switch id {
	case "iphone-17-pro":
		return "17Pro"
	case "iphone-12-mini":
		return "12mini"
	case "iphone-13-mini":
		return "13mini"
	case "ipad-pro-11":
		return "iPad11"
	case "ipad-pro-13-landscape":
		return "iPad13 landscape"
	default:
		return id
	}
}

func round2(v float64) float64 {
	return math.Round(v*100) / 100
}

func encodePng(path string, img image.Image) error {
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	defer f.Close()
	enc := png.Encoder{CompressionLevel: png.BestSpeed}
	return enc.Encode(f, img)
}

func drawRectBorder(dst *image.RGBA, x, y, w, h int, c color.RGBA) {
	for i := x; i < x+w; i++ {
		dst.SetRGBA(i, y, c)
		dst.SetRGBA(i, y+h-1, c)
	}
	for j := y; j < y+h; j++ {
		dst.SetRGBA(x, j, c)
		dst.SetRGBA(x+w-1, j, c)
	}
}

func resizeBilinear(img image.Image, dstW, dstH int) *image.RGBA {
	src := toRGBA(img)
	sb := src.Bounds()
	sw, sh := sb.Dx(), sb.Dy()
	dst := image.NewRGBA(image.Rect(0, 0, dstW, dstH))
	if sw == 0 || sh == 0 {
		return dst
	}
	xRatio := float64(sw-1) / math.Max(1, float64(dstW-1))
	yRatio := float64(sh-1) / math.Max(1, float64(dstH-1))

	for dy := 0; dy < dstH; dy++ {
		sy := float64(dy) * yRatio
		y0 := int(math.Floor(sy))
		y1 := minInt(y0+1, sh-1)
		wy := sy - float64(y0)
		for dx := 0; dx < dstW; dx++ {
			sx := float64(dx) * xRatio
			x0 := int(math.Floor(sx))
			x1 := minInt(x0+1, sw-1)
			wx := sx - float64(x0)

			p00 := src.Pix[y0*src.Stride+x0*4:]
			p10 := src.Pix[y0*src.Stride+x1*4:]
			p01 := src.Pix[y1*src.Stride+x0*4:]
			p11 := src.Pix[y1*src.Stride+x1*4:]

			blend := func(c00, c10, c01, c11 uint8) uint8 {
				top := float64(c00)*(1-wx) + float64(c10)*wx
				bot := float64(c01)*(1-wx) + float64(c11)*wx
				v := top*(1-wy) + bot*wy
				if v < 0 {
					return 0
				}
				if v > 255 {
					return 255
				}
				return uint8(v + 0.5)
			}
			out := dst.Pix[dy*dst.Stride+dx*4:]
			for c := 0; c < 4; c++ {
				out[c] = blend(p00[c], p10[c], p01[c], p11[c])
			}
		}
	}
	return dst
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

// Compact crisp 5x7 ASCII bitmap font for self-contained contact sheet labels.
var font5x7 = map[rune][7]uint8{
	'A': {0x0E, 0x11, 0x11, 0x1F, 0x11, 0x11, 0x11},
	'B': {0x1E, 0x11, 0x11, 0x1E, 0x11, 0x11, 0x1E},
	'C': {0x0E, 0x11, 0x10, 0x10, 0x10, 0x11, 0x0E},
	'D': {0x1C, 0x12, 0x11, 0x11, 0x11, 0x12, 0x1C},
	'E': {0x1F, 0x10, 0x10, 0x1E, 0x10, 0x10, 0x1F},
	'F': {0x1F, 0x10, 0x10, 0x1E, 0x10, 0x10, 0x10},
	'G': {0x0E, 0x11, 0x10, 0x17, 0x11, 0x11, 0x0F},
	'H': {0x11, 0x11, 0x11, 0x1F, 0x11, 0x11, 0x11},
	'I': {0x0E, 0x04, 0x04, 0x04, 0x04, 0x04, 0x0E},
	'J': {0x07, 0x02, 0x02, 0x02, 0x12, 0x12, 0x0C},
	'K': {0x11, 0x12, 0x14, 0x18, 0x14, 0x12, 0x11},
	'L': {0x10, 0x10, 0x10, 0x10, 0x10, 0x10, 0x1F},
	'M': {0x11, 0x1B, 0x15, 0x15, 0x11, 0x11, 0x11},
	'N': {0x11, 0x19, 0x15, 0x13, 0x11, 0x11, 0x11},
	'O': {0x0E, 0x11, 0x11, 0x11, 0x11, 0x11, 0x0E},
	'P': {0x1E, 0x11, 0x11, 0x1E, 0x10, 0x10, 0x10},
	'Q': {0x0E, 0x11, 0x11, 0x11, 0x15, 0x12, 0x0D},
	'R': {0x1E, 0x11, 0x11, 0x1E, 0x14, 0x12, 0x11},
	'S': {0x0F, 0x10, 0x10, 0x0E, 0x01, 0x01, 0x1E},
	'T': {0x1F, 0x04, 0x04, 0x04, 0x04, 0x04, 0x04},
	'U': {0x11, 0x11, 0x11, 0x11, 0x11, 0x11, 0x0E},
	'V': {0x11, 0x11, 0x11, 0x11, 0x11, 0x0A, 0x04},
	'W': {0x11, 0x11, 0x11, 0x15, 0x15, 0x1B, 0x11},
	'X': {0x11, 0x11, 0x0A, 0x04, 0x0A, 0x11, 0x11},
	'Y': {0x11, 0x11, 0x0A, 0x04, 0x04, 0x04, 0x04},
	'Z': {0x1F, 0x01, 0x02, 0x04, 0x08, 0x10, 0x1F},
	'0': {0x0E, 0x11, 0x13, 0x15, 0x19, 0x11, 0x0E},
	'1': {0x04, 0x0C, 0x04, 0x04, 0x04, 0x04, 0x0E},
	'2': {0x0E, 0x11, 0x01, 0x02, 0x04, 0x08, 0x1F},
	'3': {0x1E, 0x01, 0x01, 0x0E, 0x01, 0x01, 0x1E},
	'4': {0x02, 0x06, 0x0A, 0x12, 0x1F, 0x02, 0x02},
	'5': {0x1F, 0x10, 0x1E, 0x01, 0x01, 0x11, 0x0E},
	'6': {0x06, 0x08, 0x10, 0x1E, 0x11, 0x11, 0x0E},
	'7': {0x1F, 0x01, 0x02, 0x04, 0x08, 0x08, 0x08},
	'8': {0x0E, 0x11, 0x11, 0x0E, 0x11, 0x11, 0x0E},
	'9': {0x0E, 0x11, 0x11, 0x0F, 0x01, 0x02, 0x0C},
	' ': {0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00},
	'.': {0x00, 0x00, 0x00, 0x00, 0x00, 0x0C, 0x0C},
	',': {0x00, 0x00, 0x00, 0x00, 0x04, 0x04, 0x08},
	':': {0x00, 0x04, 0x04, 0x00, 0x04, 0x04, 0x00},
	'-': {0x00, 0x00, 0x00, 0x1F, 0x00, 0x00, 0x00},
	'_': {0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x1F},
	'/': {0x01, 0x02, 0x02, 0x04, 0x08, 0x08, 0x10},
	'|': {0x04, 0x04, 0x04, 0x04, 0x04, 0x04, 0x04},
	'#': {0x0A, 0x1F, 0x0A, 0x0A, 0x1F, 0x0A, 0x00},
	'%': {0x19, 0x1A, 0x02, 0x04, 0x08, 0x0B, 0x13},
	'(': {0x02, 0x04, 0x08, 0x08, 0x08, 0x04, 0x02},
	')': {0x08, 0x04, 0x02, 0x02, 0x02, 0x04, 0x08},
	'@': {0x0E, 0x11, 0x17, 0x15, 0x17, 0x10, 0x0E},
}

func drawText(dst *image.RGBA, x, y int, s string, scale int, c color.RGBA) {
	if scale < 1 {
		scale = 1
	}
	cx := x
	for _, r := range strings.ToUpper(s) {
		glyph, ok := font5x7[r]
		if !ok {
			glyph = font5x7[' ']
		}
		for row := 0; row < 7; row++ {
			bits := glyph[row]
			for col := 0; col < 5; col++ {
				if (bits & (1 << (4 - col))) != 0 {
					for sy := 0; sy < scale; sy++ {
						for sx := 0; sx < scale; sx++ {
							px := cx + col*scale + sx
							py := y + row*scale + sy
							if px >= 0 && py >= 0 && px < dst.Bounds().Dx() && py < dst.Bounds().Dy() {
								dst.SetRGBA(px, py, c)
							}
						}
					}
				}
			}
		}
		cx += 6 * scale
	}
}

// Keep sort imported for deterministic ordering if needed later.
var _ = sort.Slice
