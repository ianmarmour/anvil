// Package firmware implements deterministic, compiler-free WBS13 firmware
// downloading, validation, and patching using YourOwnWeigh (MIT) recipes.
package firmware

import (
	"context"
	"crypto/sha256"
	_ "embed"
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
	"time"
)

//go:embed recipes/WBS13.json
var wbs13RecipeJSON []byte

const (
	WBS13PinnedVersion      = 103
	WBS13PinnedOutputSHA256 = "c04427e3ce4278334ae8ef34874c4e69b8936917add8f6f5dc0255df6edf45e4"
	WBS13FallbackURL        = "https://wbs13-fw.withings.net/wbs13/wbs13_1311_lb2w93.bin"
	userAgent               = "anvil/1.0 (+https://github.com/ianmarmour/anvil)"
)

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

// ImageMeta summarizes a validated WBS13 firmware image.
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

// WBS13Recipe loads and pin-verifies the embedded WBS13 recipe.
func WBS13Recipe() (*Recipe, error) {
	var r Recipe
	if err := json.Unmarshal(wbs13RecipeJSON, &r); err != nil {
		return nil, fmt.Errorf("parse embedded WBS13 recipe: %w", err)
	}
	if r.Model != "WBS13" || r.Version != WBS13PinnedVersion || r.OutputSHA256 != WBS13PinnedOutputSHA256 {
		return nil, errors.New("embedded WBS13 recipe pin mismatch")
	}
	return &r, nil
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// Inspect validates the 88-byte WBS13 TLV header, all 4 component CRCs,
// bootloader/wireless/Wi-Fi resource hashes, and application bounds/versions.
func Inspect(data []byte, r *Recipe) (*ImageMeta, error) {
	if len(data) < 0x100 || len(data) > r.MaxSize {
		return nil, fmt.Errorf("image size %d outside WBS13 bounds [256, %d]", len(data), r.MaxSize)
	}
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

	digest := sha256Hex(data)
	classification := "custom"
	releaseID := ""
	switch digest {
	case r.OutputSHA256:
		classification = "known_release"
		releaseID = fmt.Sprintf("WBS13-%d", appVersion)
	case r.SourceSHA256:
		classification = "known_stock"
	}

	return &ImageMeta{
		Model:          "WBS13",
		Version:        appVersion,
		Size:           len(data),
		SHA256:         digest,
		Bootloader:     r.Bootloader,
		Classification: classification,
		ReleaseID:      releaseID,
	}, nil
}

// Apply patches a verified WBS13 stock v1311 image into the pinned YOW v103 image.
func Apply(source []byte, r *Recipe) ([]byte, error) {
	if len(source) != r.SourceSize || sha256Hex(source) != r.SourceSHA256 {
		return nil, fmt.Errorf("stock image length/hash mismatch (got %d bytes, sha256=%s)", len(source), sha256Hex(source))
	}
	if _, err := Inspect(source, r); err != nil {
		return nil, fmt.Errorf("inspect stock image: %w", err)
	}

	at := r.ExpansionAt
	n := r.ExpansionSize
	if at <= 0x58 || at >= len(source)-4 {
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
		return nil, fmt.Errorf("patched image differs from pinned release (got %d bytes, sha256=%s)", len(out), sha256Hex(out))
	}
	if _, err := Inspect(out, r); err != nil {
		return nil, fmt.Errorf("inspect patched image: %w", err)
	}
	return out, nil
}

// Generate downloads (or loads from cache) the stock v1311 image, applies
// the pinned YOW v103 recipe, verifies every hash and CRC, and saves the result.
func Generate(ctx context.Context, cacheDir string, progress func(stage string)) ([]byte, *ImageMeta, string, error) {
	if progress == nil {
		progress = func(string) {}
	}
	r, err := WBS13Recipe()
	if err != nil {
		return nil, nil, "", err
	}

	stockPath := filepath.Join(cacheDir, "stock", r.SourceSHA256+".bin")
	var source []byte
	if b, err := os.ReadFile(stockPath); err == nil && len(b) == r.SourceSize && sha256Hex(b) == r.SourceSHA256 {
		progress("Using cached stock WBS13 v1311 firmware")
		source = b
	} else {
		progress("Downloading stock WBS13 v1311 firmware from Withings CDN")
		source, err = downloadStock(ctx, r)
		if err != nil {
			return nil, nil, "", err
		}
		if err := atomicWriteFile(stockPath, source, 0o600); err != nil {
			return nil, nil, "", fmt.Errorf("cache stock firmware: %w", err)
		}
	}

	progress("Validating stock image and applying YOW v103 patch")
	patched, err := Apply(source, r)
	if err != nil {
		return nil, nil, "", err
	}
	meta, err := Inspect(patched, r)
	if err != nil {
		return nil, nil, "", err
	}

	filename := fmt.Sprintf("wbs13_yow_%d.bin", meta.Version)
	meta.Filename = filename
	outPath := filepath.Join(cacheDir, "generated", filename)
	if err := atomicWriteFile(outPath, patched, 0o600); err != nil {
		return nil, nil, "", fmt.Errorf("write patched firmware: %w", err)
	}

	receipt := Receipt{
		Format:                     "YOW-image-v1",
		Model:                      "WBS13",
		ImageFile:                  filename,
		SHA256:                     meta.SHA256,
		FirmwareVersion:            meta.Version,
		BootloaderVersion:          r.Bootloader,
		OwnerConfigProtocolVersion: r.OwnerProtocol,
	}
	receiptBytes, _ := json.MarshalIndent(receipt, "", "  ")
	receiptBytes = append(receiptBytes, '\n')
	receiptPath := filepath.Join(cacheDir, "generated", fmt.Sprintf("wbs13_yow_%d.yow.json", meta.Version))
	if err := atomicWriteFile(receiptPath, receiptBytes, 0o600); err != nil {
		return nil, nil, "", fmt.Errorf("write firmware receipt: %w", err)
	}

	progress("Patched WBS13 v103 firmware verified and ready")
	return patched, meta, outPath, nil
}

func downloadStock(ctx context.Context, r *Recipe) ([]byte, error) {
	client := &http.Client{
		Timeout: 60 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return errors.New("firmware CDN redirected; refusing unpinned location")
		},
	}

	urls := []string{r.URL}
	if r.URL != WBS13FallbackURL {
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
	return nil, fmt.Errorf("download stock WBS13 firmware: %w", lastErr)
}

func atomicWriteFile(path string, data []byte, perm os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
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
