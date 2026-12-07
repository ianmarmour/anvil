// Package firmware implements deterministic, compiler-free firmware downloading,
// validation, patching, and offline Git-LFS archive loading using YourOwnWeigh
// (MIT) recipes across all supported Withings scale models.
package firmware

import (
	"context"
	"crypto/sha256"
	"embed"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

//go:embed recipes/*.json
var recipeFS embed.FS

const (
	WBS13PinnedVersion      = 103
	WBS13PinnedOutputSHA256 = "c04427e3ce4278334ae8ef34874c4e69b8936917add8f6f5dc0255df6edf45e4"
	WBS13FallbackURL        = "https://wbs13-fw.withings.net/wbs13/wbs13_1311_lb2w93.bin"
	userAgent               = "anvil/1.0 (+https://github.com/ianmarmour/anvil)"
)

type pinnedRelease struct {
	version uint32
	sha256  string
}

var pinnedReleases = map[string]pinnedRelease{
	"WBS02": {version: 1023, sha256: "3ed6bcf5d282f84d022644a21d78f577650bd55e9f354607fcdcd5d3938dff4e"},
	"WBS03": {version: 102, sha256: "97d0bbd2cbbdfb81872f05aa6a395d2c3c856553ec3ecf89e679a1fc6dabb34a"},
	"WBS04": {version: 101, sha256: "1596278ebdf4ba09bc22e7b519087add8f2e5548f630fad235cbdb2f24681a6d"},
	"WBS05": {version: 100, sha256: "0fb9543739ca4c17eadcb2225ae3b1ee0d48b136bdf57507b1f9c2206ed1b483"},
	"WBS06": {version: 127, sha256: "419aeafa0ab3a60197dfc6909b27381477498ac3688cd147ae0d675cf5a6b808"},
	"WBS13": {version: WBS13PinnedVersion, sha256: WBS13PinnedOutputSHA256},
}

// Recipe describes a YOW-recipe-v1 binary patch for a Withings scale image.
type Recipe struct {
	Version              uint32                `json:"version"`
	StockVersion         uint32                `json:"stockVersion"`
	Bootloader           uint32                `json:"bootloader"`
	Container            string                `json:"container"`
	SourceSize           int                   `json:"sourceSize"`
	OutputSize           int                   `json:"outputSize"`
	ExpansionAt          int                   `json:"expansionAt"`
	ExpansionSize        int                   `json:"expansionSize"`
	SourceSHA256         string                `json:"sourceSha256"`
	OutputSHA256         string                `json:"outputSha256"`
	URL                  string                `json:"url"`
	OwnerProtocol        int                   `json:"ownerProtocol"`
	HostLimit            int                   `json:"hostLimit"`
	MaxSize              int                   `json:"maxSize"`
	FlashLimit           uint32                `json:"flashLimit"`
	RuntimeVersionOffset int                   `json:"runtimeVersionOffset"`
	ApplicationMaxSize   uint32                `json:"applicationMaxSize"`
	Format               string                `json:"format"`
	Model                string                `json:"model"`
	SourceCopies         []SourceCopy          `json:"sourceCopies"`
	Writes               []WritePatch          `json:"writes"`
	Resources            []ResourceExpectation `json:"resources"`
	StackPointer         uint32                `json:"stackPointer"`
}

type SourceCopy struct {
	SourceOffset int `json:"sourceOffset"`
	Offset       int `json:"offset"`
	Length       int `json:"length"`
}

type WritePatch struct {
	Offset       int    `json:"offset"`
	Length       int    `json:"length"`
	BeforeSHA256 string `json:"beforeSha256"`
	Hex          string `json:"hex"`
}

type ResourceExpectation struct {
	Index   int    `json:"index"`
	Size    uint32 `json:"size"`
	Version uint32 `json:"version"`
	SHA256  string `json:"sha256"`
	Type    uint16 `json:"type"`
}

// ImageMeta summarizes a validated Withings firmware image.
type ImageMeta struct {
	Model          string `json:"model"`
	Version        uint32 `json:"version"`
	Size           int    `json:"size"`
	SHA256         string `json:"sha256"`
	Bootloader     uint32 `json:"bootloader"`
	Classification string `json:"classification"` // known_release | known_stock | custom
	ReleaseID      string `json:"releaseId,omitempty"`
	Filename       string `json:"filename,omitempty"`
}

// Receipt records metadata for a generated firmware file.
type Receipt struct {
	Format                     string `json:"format"`
	Model                      string `json:"model"`
	ImageFile                  string `json:"imageFile"`
	SHA256                     string `json:"sha256"`
	FirmwareVersion            uint32 `json:"firmwareVersion"`
	BootloaderVersion          uint32 `json:"bootloaderVersion"`
	OwnerConfigProtocolVersion int    `json:"ownerConfigProtocolVersion"`
}

// ArchiveEntry documents one model's archived stock and patched images.
type ArchiveEntry struct {
	Model           string `json:"model"`
	Bootloader      uint32 `json:"bootloader"`
	StockVersion    uint32 `json:"stock_version"`
	StockFile       string `json:"stock_file"`
	StockSize       int    `json:"stock_size"`
	StockSHA256     string `json:"stock_sha256"`
	PatchedVersion  uint32 `json:"patched_version"`
	PatchedFile     string `json:"patched_file"`
	PatchedSize     int    `json:"patched_size"`
	PatchedSHA256   string `json:"patched_sha256"`
	UpstreamURL     string `json:"upstream_url"`
	OwnerProtocol   int    `json:"owner_protocol"`
	HostnameMaxByte int    `json:"hostname_max_bytes"`
}

// Models returns the sorted list of all models with embedded recipes.
func Models() []string {
	out := make([]string, 0, len(pinnedReleases))
	for m := range pinnedReleases {
		out = append(out, m)
	}
	sort.Strings(out)
	return out
}

// RecipeFor loads and pin-verifies the embedded recipe for a scale model.
func RecipeFor(model string) (*Recipe, error) {
	model = strings.ToUpper(strings.TrimSpace(model))
	pin, ok := pinnedReleases[model]
	if !ok {
		return nil, fmt.Errorf("unsupported scale model %q", model)
	}
	raw, err := recipeFS.ReadFile("recipes/" + model + ".json")
	if err != nil {
		return nil, fmt.Errorf("read embedded %s recipe: %w", model, err)
	}
	var r Recipe
	if err := json.Unmarshal(raw, &r); err != nil {
		return nil, fmt.Errorf("parse embedded %s recipe: %w", model, err)
	}
	if r.Model != model || r.Version != pin.version || r.OutputSHA256 != pin.sha256 {
		return nil, fmt.Errorf("embedded %s recipe pin mismatch", model)
	}
	return &r, nil
}

// WBS13Recipe loads and pin-verifies the embedded WBS13 recipe.
func WBS13Recipe() (*Recipe, error) {
	return RecipeFor("WBS13")
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// Inspect validates either a WBS13 TLV container or a legacy Withings scale
// container (WBS02–WBS06), checking all CRCs, resource hashes, and bounds.
func Inspect(data []byte, r *Recipe) (*ImageMeta, error) {
	if len(data) < 0x100 || len(data) > r.MaxSize {
		return nil, fmt.Errorf("image size %d outside %s bounds [256, %d]", len(data), r.Model, r.MaxSize)
	}
	if r.Model == "WBS13" || r.Container == "wbs13-tlv" {
		return inspectWBS13(data, r)
	}
	return inspectLegacy(data, r)
}

func inspectWBS13(data []byte, r *Recipe) (*ImageMeta, error) {
	outerType := binary.LittleEndian.Uint16(data[0:2])
	outerLen := binary.LittleEndian.Uint16(data[2:4])
	if outerType != 1 || outerLen != 80 {
		return nil, fmt.Errorf("invalid WBS13 container header (%d, %d)", outerType, outerLen)
	}
	headerCRC := binary.LittleEndian.Uint32(data[84:88])
	if got := crc32.ChecksumIEEE(data[:84]); got != headerCRC {
		return nil, fmt.Errorf("WBS13 header CRC mismatch: got %08x want %08x", got, headerCRC)
	}

	expectedKinds := [4]uint16{1, 4, 12, 13}
	var appStart, appSize, appVersion uint32
	offset := uint32(88)
	for i := 0; i < 4; i++ {
		rec := data[4+20*i : 4+20*(i+1)]
		kind := binary.LittleEndian.Uint16(rec[0:2])
		length := binary.LittleEndian.Uint16(rec[2:4])
		start := binary.LittleEndian.Uint32(rec[4:8])
		size := binary.LittleEndian.Uint32(rec[8:12])
		crc := binary.LittleEndian.Uint32(rec[12:16])
		version := binary.LittleEndian.Uint32(rec[16:20])

		if kind != expectedKinds[i] || length != 16 || start != offset || size == 0 || size%4 != 0 || uint64(start)+uint64(size) > uint64(len(data)) {
			return nil, fmt.Errorf("WBS13 component %d layout invalid", i)
		}
		comp := data[start : start+size]
		if got := crc32.ChecksumIEEE(comp); got != crc {
			return nil, fmt.Errorf("WBS13 component %d CRC mismatch: got %08x want %08x", i, got, crc)
		}
		offset += size

		if i == 0 {
			appStart, appSize, appVersion = start, size, version
		} else {
			if i-1 >= len(r.Resources) {
				return nil, fmt.Errorf("recipe missing resource expectation %d", i)
			}
			exp := r.Resources[i-1]
			if kind != exp.Type || size != exp.Size || version != exp.Version || sha256Hex(comp) != exp.SHA256 {
				return nil, fmt.Errorf("WBS13 resource %d (type %d) differs from baseline", i, kind)
			}
		}
	}
	if int(offset) != len(data) {
		return nil, fmt.Errorf("WBS13 container has %d trailing bytes", len(data)-int(offset))
	}

	stackPtr := binary.LittleEndian.Uint32(data[appStart : appStart+4])
	resetVec := binary.LittleEndian.Uint32(data[appStart+4 : appStart+8])
	runtimeOff := uint32(r.RuntimeVersionOffset)
	if appVersion == 0 || appVersion > 0xFFFFFF ||
		stackPtr != r.StackPointer ||
		resetVec&1 == 0 ||
		(resetVec&^1) < 0x08008000 ||
		(resetVec&^1) >= 0x08008000+appSize ||
		appSize > r.ApplicationMaxSize ||
		runtimeOff < appStart || runtimeOff > appStart+appSize-4 ||
		binary.LittleEndian.Uint32(data[runtimeOff:runtimeOff+4]) != appVersion ||
		binary.LittleEndian.Uint32(data[appStart+appSize-4:appStart+appSize]) != appVersion {
		return nil, errors.New("WBS13 application identity, version, or flash bounds mismatch")
	}

	return classifyMeta(data, r, appVersion), nil
}

func inspectLegacy(data []byte, r *Recipe) (*ImageMeta, error) {
	u32 := func(off int) uint32 {
		return binary.LittleEndian.Uint32(data[off : off+4])
	}
	n := len(data)
	if int(u32(0)) != n || u32(4) != 1 || u32(0x2C) != 0x500001 {
		return nil, fmt.Errorf("invalid %s container header", r.Model)
	}
	if u32(0x28) != crc32.ChecksumIEEE(data[:0x28]) ||
		u32(0x80) != crc32.ChecksumIEEE(data[0x2C:0x80]) ||
		u32(n-4) != crc32.ChecksumIEEE(data[:n-4]) {
		return nil, fmt.Errorf("%s container CRC mismatch", r.Model)
	}
	version := u32(8)
	if version == 0 || version > 0xFFFFFF {
		return nil, fmt.Errorf("invalid %s firmware version %d", r.Model, version)
	}

	type section struct {
		kind, start, size, crc, detail uint32
	}
	var recs [4]section
	for i := 0; i < 4; i++ {
		base := 0x30 + 20*i
		recs[i] = section{
			kind:   u32(base),
			start:  u32(base + 4),
			size:   u32(base + 8),
			crc:    u32(base + 12),
			detail: u32(base + 16),
		}
	}
	for i, rec := range recs {
		end := uint32(n - 4)
		if i < 3 {
			end = recs[i+1].start
		}
		if rec.kind != uint32(0x100001+i) || rec.start < 0x84 || rec.size == 0 || rec.start+rec.size > end || end > uint32(n-4) {
			return nil, fmt.Errorf("%s section %d bounds invalid", r.Model, i+1)
		}
		if crc32.ChecksumIEEE(data[rec.start:end]) != rec.crc {
			return nil, fmt.Errorf("%s section %d CRC mismatch", r.Model, i+1)
		}
		if i > 0 {
			if i-1 >= len(r.Resources) {
				return nil, fmt.Errorf("%s recipe missing resource %d", r.Model, i)
			}
			exp := r.Resources[i-1]
			if rec.size != exp.Size || rec.detail != exp.Version || sha256Hex(data[rec.start:rec.start+rec.size]) != exp.SHA256 {
				return nil, fmt.Errorf("%s resource %d differs from baseline", r.Model, i)
			}
		}
	}

	app := recs[0]
	boot := recs[3]
	if app.start != 0x84 || app.detail != version || u32(int(app.start+app.size-4)) != version || u32(0x84) != r.StackPointer {
		return nil, fmt.Errorf("%s application identity/version mismatch", r.Model)
	}
	flashLimit := r.FlashLimit
	if flashLimit == 0 {
		flashLimit = 0x80000
	}
	resetVec := u32(0x88)
	if app.size+0x4000 > flashLimit || resetVec&1 == 0 || (resetVec&^1) < 0x4000 || (resetVec&^1) >= app.size+0x4000 {
		return nil, fmt.Errorf("%s application flash bounds/reset vector invalid", r.Model)
	}
	if u32(r.ExpansionAt-4) != version || u32(int(boot.start+boot.size-4)) != r.Bootloader {
		return nil, fmt.Errorf("%s runtime or bootloader version differs", r.Model)
	}
	if u32(0x18) != recs[1].start || u32(0x1C) != recs[1].size || u32(0x20) != recs[2].start || u32(0x24) != recs[2].size {
		return nil, fmt.Errorf("%s legacy radio offsets mismatch", r.Model)
	}
	if u32(0x10) != app.size || u32(0x14) != app.crc {
		return nil, fmt.Errorf("%s legacy application size/CRC mismatch", r.Model)
	}

	return classifyMeta(data, r, version), nil
}

func classifyMeta(data []byte, r *Recipe, version uint32) *ImageMeta {
	digest := sha256Hex(data)
	classification := "custom"
	releaseID := ""
	switch digest {
	case r.OutputSHA256:
		classification = "known_release"
		releaseID = fmt.Sprintf("%s-%d", r.Model, version)
	case r.SourceSHA256:
		classification = "known_stock"
	}
	return &ImageMeta{
		Model:          r.Model,
		Version:        version,
		Size:           len(data),
		SHA256:         digest,
		Bootloader:     r.Bootloader,
		Classification: classification,
		ReleaseID:      releaseID,
	}
}

// Apply patches a verified stock image into its pinned YOW image.
func Apply(source []byte, r *Recipe) ([]byte, error) {
	if len(source) != r.SourceSize || sha256Hex(source) != r.SourceSHA256 {
		return nil, fmt.Errorf("stock %s image length/hash mismatch (got %d bytes, sha256=%s)", r.Model, len(source), sha256Hex(source))
	}
	if _, err := Inspect(source, r); err != nil {
		return nil, fmt.Errorf("inspect stock %s image: %w", r.Model, err)
	}

	at := r.ExpansionAt
	n := r.ExpansionSize
	minAt := 0x84
	if r.Model == "WBS13" {
		minAt = 0x58
	}
	if at <= minAt || at >= len(source)-4 {
		return nil, errors.New("invalid expansion offset")
	}
	if n != 0 && n != 4096 && n != 8192 && n != 16384 {
		return nil, fmt.Errorf("invalid expansion size %d", n)
	}

	out := make([]byte, len(source)+n)
	copy(out[:at], source[:at])
	copy(out[at+n:], source[at:])

	for _, c := range r.SourceCopies {
		if c.Offset < at || c.Offset+c.Length > at+n || c.SourceOffset < 0 || c.SourceOffset+c.Length > len(source) {
			return nil, errors.New("recipe sourceCopy out of bounds")
		}
		copy(out[c.Offset:c.Offset+c.Length], source[c.SourceOffset:c.SourceOffset+c.Length])
	}

	prevEnd := 0
	for i, w := range r.Writes {
		val, err := hex.DecodeString(w.Hex)
		if err != nil {
			return nil, fmt.Errorf("write %d invalid hex: %w", i, err)
		}
		if w.Offset < prevEnd || w.Length != len(val) || w.Offset+w.Length > len(out) {
			return nil, fmt.Errorf("write %d out of bounds or unsorted", i)
		}
		if got := sha256Hex(out[w.Offset : w.Offset+w.Length]); got != w.BeforeSHA256 {
			return nil, fmt.Errorf("write %d preimage sha256 mismatch", i)
		}
		copy(out[w.Offset:w.Offset+w.Length], val)
		prevEnd = w.Offset + w.Length
	}

	if len(out) != r.OutputSize || sha256Hex(out) != r.OutputSHA256 {
		return nil, fmt.Errorf("patched %s image differs from pinned release (got %d bytes, sha256=%s)", r.Model, len(out), sha256Hex(out))
	}
	if _, err := Inspect(out, r); err != nil {
		return nil, fmt.Errorf("inspect patched %s image: %w", r.Model, err)
	}
	return out, nil
}

// StockFilename returns the canonical archived filename for a model's stock image.
func StockFilename(r *Recipe) string {
	return fmt.Sprintf("%s_stock_%d.bin", strings.ToLower(r.Model), r.StockVersion)
}

// PatchedFilename returns the canonical archived filename for a model's YOW image.
func PatchedFilename(r *Recipe) string {
	return fmt.Sprintf("%s_yow_%d.bin", strings.ToLower(r.Model), r.Version)
}

// Generate loads (preferring local Git-LFS firmware/ archives, then cache, then
// Withings CDN) and verifies the pinned WBS13 YOW v103 image.
func Generate(ctx context.Context, cacheDir string, progress func(stage string)) ([]byte, *ImageMeta, string, error) {
	return GenerateModel(ctx, "WBS13", defaultArchiveDir(), cacheDir, progress)
}

// GenerateModel loads or builds a verified patched firmware image for model.
// It checks localDir (e.g., repo Git-LFS `firmware/`) first so flashing works
// completely offline even if upstream CDNs are unreachable.
func GenerateModel(ctx context.Context, model, localDir, cacheDir string, progress func(stage string)) ([]byte, *ImageMeta, string, error) {
	if progress == nil {
		progress = func(string) {}
	}
	r, err := RecipeFor(model)
	if err != nil {
		return nil, nil, "", err
	}

	// 1. Prefer verified local Git-LFS patched image if checked out.
	if localDir != "" {
		patchedPath := filepath.Join(localDir, "patched", PatchedFilename(r))
		if b, err := os.ReadFile(patchedPath); err == nil && len(b) == r.OutputSize && sha256Hex(b) == r.OutputSHA256 {
			if meta, err := Inspect(b, r); err == nil {
				meta.Filename = PatchedFilename(r)
				progress(fmt.Sprintf("Using verified local %s YOW v%d firmware (%s)", r.Model, r.Version, patchedPath))
				return b, meta, patchedPath, nil
			}
		}
	}

	// 2. Load stock image from local Git-LFS archive, local cache, or upstream CDN.
	var source []byte
	if localDir != "" {
		localStock := filepath.Join(localDir, "stock", StockFilename(r))
		if b, err := os.ReadFile(localStock); err == nil && len(b) == r.SourceSize && sha256Hex(b) == r.SourceSHA256 {
			progress(fmt.Sprintf("Using local archived stock %s v%d firmware", r.Model, r.StockVersion))
			source = b
		}
	}

	stockCachePath := filepath.Join(cacheDir, "stock", r.SourceSHA256+".bin")
	if source == nil {
		if b, err := os.ReadFile(stockCachePath); err == nil && len(b) == r.SourceSize && sha256Hex(b) == r.SourceSHA256 {
			progress(fmt.Sprintf("Using cached stock %s v%d firmware", r.Model, r.StockVersion))
			source = b
		}
	}

	if source == nil {
		progress(fmt.Sprintf("Downloading stock %s v%d firmware from Withings CDN", r.Model, r.StockVersion))
		source, err = downloadStock(ctx, r)
		if err != nil {
			return nil, nil, "", err
		}
		if cacheDir != "" {
			if err := atomicWriteFile(stockCachePath, source, 0o600); err != nil {
				return nil, nil, "", fmt.Errorf("cache stock firmware: %w", err)
			}
		}
	}

	progress(fmt.Sprintf("Validating stock %s image and applying YOW v%d patch", r.Model, r.Version))
	patched, err := Apply(source, r)
	if err != nil {
		return nil, nil, "", err
	}
	meta, err := Inspect(patched, r)
	if err != nil {
		return nil, nil, "", err
	}

	filename := PatchedFilename(r)
	meta.Filename = filename
	outPath := filepath.Join(cacheDir, "generated", filename)
	if cacheDir != "" {
		if err := atomicWriteFile(outPath, patched, 0o600); err != nil {
			return nil, nil, "", fmt.Errorf("write patched firmware: %w", err)
		}
		receipt := Receipt{
			Format:                     "YOW-image-v1",
			Model:                      r.Model,
			ImageFile:                  filename,
			SHA256:                     meta.SHA256,
			FirmwareVersion:            meta.Version,
			BootloaderVersion:          r.Bootloader,
			OwnerConfigProtocolVersion: r.OwnerProtocol,
		}
		receiptBytes, _ := json.MarshalIndent(receipt, "", "  ")
		receiptBytes = append(receiptBytes, '\n')
		receiptPath := filepath.Join(cacheDir, "generated", strings.TrimSuffix(filename, ".bin")+".yow.json")
		if err := atomicWriteFile(receiptPath, receiptBytes, 0o600); err != nil {
			return nil, nil, "", fmt.Errorf("write firmware receipt: %w", err)
		}
	}

	progress(fmt.Sprintf("Patched %s v%d firmware verified and ready", r.Model, r.Version))
	return patched, meta, outPath, nil
}

// SyncArchive downloads (if missing), verifies, and patches all supported scale
// models into outDir/{stock,patched}/ and writes outDir/manifest.json.
func SyncArchive(ctx context.Context, outDir string, progress func(stage string)) ([]ArchiveEntry, error) {
	if progress == nil {
		progress = func(string) {}
	}
	models := Models()
	entries := make([]ArchiveEntry, 0, len(models))

	for _, model := range models {
		r, err := RecipeFor(model)
		if err != nil {
			return nil, err
		}
		stockRel := filepath.Join("stock", StockFilename(r))
		stockAbs := filepath.Join(outDir, stockRel)
		var stock []byte
		if b, err := os.ReadFile(stockAbs); err == nil && len(b) == r.SourceSize && sha256Hex(b) == r.SourceSHA256 {
			progress(fmt.Sprintf("[%s] stock v%d already verified locally", model, r.StockVersion))
			stock = b
		} else {
			progress(fmt.Sprintf("[%s] downloading stock v%d...", model, r.StockVersion))
			stock, err = downloadStock(ctx, r)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", model, err)
			}
			if err := atomicWriteFile(stockAbs, stock, 0o644); err != nil {
				return nil, fmt.Errorf("write %s: %w", stockAbs, err)
			}
		}

		patchedRel := filepath.Join("patched", PatchedFilename(r))
		patchedAbs := filepath.Join(outDir, patchedRel)
		progress(fmt.Sprintf("[%s] patching v%d -> YOW v%d...", model, r.StockVersion, r.Version))
		patched, err := Apply(stock, r)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", model, err)
		}
		if err := atomicWriteFile(patchedAbs, patched, 0o644); err != nil {
			return nil, fmt.Errorf("write %s: %w", patchedAbs, err)
		}

		entries = append(entries, ArchiveEntry{
			Model:           r.Model,
			Bootloader:      r.Bootloader,
			StockVersion:    r.StockVersion,
			StockFile:       filepath.ToSlash(stockRel),
			StockSize:       len(stock),
			StockSHA256:     r.SourceSHA256,
			PatchedVersion:  r.Version,
			PatchedFile:     filepath.ToSlash(patchedRel),
			PatchedSize:     len(patched),
			PatchedSHA256:   r.OutputSHA256,
			UpstreamURL:     r.URL,
			OwnerProtocol:   r.OwnerProtocol,
			HostnameMaxByte: r.HostLimit,
		})
	}

	manifestBytes, err := json.MarshalIndent(map[string]any{
		"format": "anvil-firmware-archive-v1",
		"models": entries,
	}, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("marshal firmware manifest: %w", err)
	}
	manifestBytes = append(manifestBytes, '\n')
	if err := atomicWriteFile(filepath.Join(outDir, "manifest.json"), manifestBytes, 0o644); err != nil {
		return nil, fmt.Errorf("write firmware manifest: %w", err)
	}
	return entries, nil
}

func defaultArchiveDir() string {
	candidates := []string{"firmware"}
	if exe, err := os.Executable(); err == nil {
		exeDir := filepath.Dir(exe)
		candidates = append(candidates,
			filepath.Join(exeDir, "firmware"),
			filepath.Join(exeDir, "..", "firmware"),
		)
	}
	for _, dir := range candidates {
		if st, err := os.Stat(dir); err == nil && st.IsDir() {
			return dir
		}
	}
	return ""
}

func downloadStock(ctx context.Context, r *Recipe) ([]byte, error) {
	client := &http.Client{
		Timeout: 60 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return errors.New("firmware CDN redirected; refusing unpinned location")
		},
	}

	urls := []string{r.URL}
	if r.Model == "WBS13" && r.URL != WBS13FallbackURL {
		urls = append(urls, WBS13FallbackURL)
	}

	var lastErr error
	for _, u := range urls {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err != nil {
			lastErr = err
			continue
		}
		req.Header.Set("User-Agent", userAgent)
		resp, err := client.Do(req)
		if err != nil {
			lastErr = err
			continue
		}
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, int64(r.SourceSize)+1))
		resp.Body.Close()
		if readErr != nil {
			lastErr = readErr
			continue
		}
		if resp.StatusCode != http.StatusOK {
			lastErr = fmt.Errorf("HTTP %d from %s", resp.StatusCode, u)
			continue
		}
		if len(body) != r.SourceSize || sha256Hex(body) != r.SourceSHA256 {
			lastErr = fmt.Errorf("downloaded stock image from %s failed hash/length check", u)
			continue
		}
		return body, nil
	}
	return nil, fmt.Errorf("download stock %s firmware: %w", r.Model, lastErr)
}

func atomicWriteFile(path string, data []byte, perm os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".anvil-fw-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer func() {
		if tmp != "" {
			_ = os.Remove(tmp)
		}
	}()
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Chmod(perm); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	tmp = ""
	return nil
}
