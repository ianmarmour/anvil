// Package shortcut builds and signs the Apple Health Sync iOS Shortcut for Anvil.
package shortcut

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/xml"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"unicode/utf16"
)

const (
	defaultServerURL = "http://YOUR-TRUENAS-IP:8080"
	defaultPassword  = "ENTER_API_PASSWORD"
	defaultUser      = "IAN"
	defaultSince     = "2026-01-01"
	defaultName      = "Anvil Health Sync"

	objectReplacementChar = "\ufffc"
)

// Config controls the defaults embedded in the generated Apple Health Sync Shortcut.
// Its zero value applies sensible placeholder defaults.
type Config struct {
	ServerURL string
	Password  string
	User      string
	Since     string
	Name      string
}

func (c Config) withDefaults() Config {
	if strings.TrimSpace(c.ServerURL) == "" {
		c.ServerURL = defaultServerURL
	}
	c.ServerURL = strings.TrimRight(strings.TrimSpace(c.ServerURL), "/")
	if c.Password == "" {
		c.Password = defaultPassword
	}
	if strings.TrimSpace(c.User) == "" {
		c.User = defaultUser
	}
	c.User = strings.TrimSpace(c.User)
	if strings.TrimSpace(c.Since) == "" {
		c.Since = defaultSince
	}
	if strings.TrimSpace(c.Name) == "" {
		c.Name = defaultName
	}
	return c
}

type plistEntry struct {
	key string
	val any
}

type plistDict []plistEntry

// Build constructs the unsigned XML property list for the Apple Health Sync Shortcut.
func Build(cfg Config) ([]byte, error) {
	cfg = cfg.withDefaults()

	var actions []any
	actions = append(actions, action("comment", plistDict{
		{"WFCommentActionText", "Edit the three Text actions below: your Anvil server URL (including http:// or https://, no trailing slash), your Sync/Admin API password, and your 3-letter user tag (e.g. IAN) or numeric ID. Logs Weight, Body Fat %, Lean Body Mass, BMI, and Heart Rate to Apple Health."},
	}))

	hostAct, hostID := textAction(cfg.ServerURL, "Server URL")
	passAct, passID := textAction(cfg.Password, "API Password")
	userAct, userID := textAction(cfg.User, "User ID or Short Name")
	actions = append(actions, hostAct, passAct, userAct)

	credsAct, credsID := textAction(
		tokenString("reader:", actionOutput(passID, "API Password")),
		"Basic Credentials",
	)
	actions = append(actions, credsAct)

	encodedID := newUUID()
	actions = append(actions, action("base64encode", plistDict{
		{"UUID", encodedID},
		{"CustomOutputName", "Encoded Credentials"},
		{"WFEncodeMode", "Encode"},
		{"WFBase64LineBreakMode", "None"},
		{"WFInput", attachment(actionOutput(credsID, "Basic Credentials"))},
	}))
	auth := actionOutput(encodedID, "Encoded Credentials")

	repeatGroup := newUUID()
	actions = append(actions, action("repeat.count", plistDict{
		{"GroupingIdentifier", repeatGroup},
		{"WFControlFlowMode", 0},
		{"WFRepeatCount", 100},
	}))

	endpoint := tokenString(
		actionOutput(hostID, "Server URL"),
		"/api/users/",
		actionOutput(userID, "User ID or Short Name"),
		"/health-sync/next?since="+cfg.Since,
	)
	nextReqID := newUUID()
	actions = append(actions, action("downloadurl", plistDict{
		{"UUID", nextReqID},
		{"CustomOutputName", "Next Reading Response"},
		{"WFURL", endpoint},
		{"WFHTTPMethod", "GET"},
		{"WFHTTPHeaders", httpHeaders(auth)},
	}))

	respTextID := newUUID()
	actions = append(actions, action("detect.text", plistDict{
		{"UUID", respTextID},
		{"CustomOutputName", "Response Text"},
		{"WFInput", attachment(actionOutput(nextReqID, "Next Reading Response"))},
	}))

	respGroup := newUUID()
	actions = append(actions, action("conditional", plistDict{
		{"GroupingIdentifier", respGroup},
		{"WFControlFlowMode", 0},
		{"WFCondition", 99},
		{"WFConditionalActionString", `"reading":`},
		{"WFInput", plistDict{
			{"Type", "Variable"},
			{"Variable", attachment(actionOutput(respTextID, "Response Text"))},
		}},
	}))

	respDictID := newUUID()
	actions = append(actions, action("detect.dictionary", plistDict{
		{"UUID", respDictID},
		{"CustomOutputName", "JSON Response"},
		{"WFInput", attachment(actionOutput(respTextID, "Response Text"))},
	}))

	actions = append(actions, action("conditional", plistDict{
		{"GroupingIdentifier", respGroup},
		{"WFControlFlowMode", 1},
	}))
	actions = append(actions, action("alert", plistDict{
		{"WFAlertActionTitle", tokenString("Anvil Sync Failed")},
		{"WFAlertActionMessage", tokenString("The server did not return a valid reading response. Check your Server URL, API password, and 3-letter user tag.")},
		{"WFAlertActionCancelButtonShown", false},
	}))
	actions = append(actions, action("exit", plistDict{}))
	actions = append(actions, action("conditional", plistDict{
		{"GroupingIdentifier", respGroup},
		{"WFControlFlowMode", 2},
	}))

	readingAct, readingID := dictionaryValue("reading", respDictID, "JSON Response", "Reading")
	actions = append(actions, readingAct)

	condGroup := newUUID()
	actions = append(actions, action("conditional", plistDict{
		{"GroupingIdentifier", condGroup},
		{"WFControlFlowMode", 0},
		{"WFCondition", 100},
		{"WFInput", plistDict{
			{"Type", "Variable"},
			{"Variable", attachment(actionOutput(readingID, "Reading"))},
		}},
	}))

	weightAct, weightID := dictionaryValue("weight_kg", readingID, "Reading", "Weight kg")
	dateAct, dateTextID := dictionaryValue("date", readingID, "Reading", "Reading Date")
	idAct, readingRowID := dictionaryValue("id", readingID, "Reading", "Reading ID")
	actions = append(actions, weightAct, dateAct, idAct)

	wpGroup := newUUID()
	actions = append(actions, action("conditional", plistDict{
		{"GroupingIdentifier", wpGroup},
		{"WFControlFlowMode", 0},
		{"WFCondition", 100},
		{"WFInput", plistDict{
			{"Type", "Variable"},
			{"Variable", attachment(actionOutput(weightID, "Weight kg"))},
		}},
	}))

	dateValID := newUUID()
	actions = append(actions, action("date", plistDict{
		{"UUID", dateValID},
		{"WFDateActionMode", "Specified Date"},
		{"WFDateActionDate", tokenString(actionOutput(dateTextID, "Reading Date"))},
	}))

	actions = append(actions, action("health.quantity.log", plistDict{
		{"UUID", newUUID()},
		{"WFQuantitySampleType", "Weight"},
		{"WFQuantitySampleQuantity", plistDict{
			{"Value", plistDict{
				{"Magnitude", actionOutput(weightID, "Weight kg")},
				{"Unit", "kg"},
			}},
			{"WFSerializationType", "WFQuantityFieldValue"},
		}},
		{"WFQuantitySampleDate", attachment(actionOutput(dateValID, "Date"))},
	}))

	actions = appendOptionalMetric(actions, readingID, dateValID, "body_fat_pct", "Body Fat %", "Body Fat Percentage", "%")
	actions = appendOptionalMetric(actions, readingID, dateValID, "lean_body_mass_kg", "Lean Body Mass kg", "Lean Body Mass", "kg")
	actions = appendOptionalMetric(actions, readingID, dateValID, "bmi", "BMI", "Body Mass Index", "count")
	actions = appendOptionalMetric(actions, readingID, dateValID, "heart_rate_bpm", "Heart Rate bpm", "Heart Rate", "count/min")

	ackURL := tokenString(
		actionOutput(hostID, "Server URL"),
		"/api/users/",
		actionOutput(userID, "User ID or Short Name"),
		"/health-sync/ack?reading_id=",
		actionOutput(readingRowID, "Reading ID"),
	)
	actions = append(actions, action("downloadurl", plistDict{
		{"UUID", newUUID()},
		{"WFURL", ackURL},
		{"WFHTTPMethod", "POST"},
		{"WFHTTPHeaders", httpHeaders(auth)},
	}))

	actions = append(actions, action("conditional", plistDict{
		{"GroupingIdentifier", wpGroup},
		{"WFControlFlowMode", 1},
	}))
	actions = append(actions, action("exit", plistDict{}))
	actions = append(actions, action("conditional", plistDict{
		{"GroupingIdentifier", wpGroup},
		{"WFControlFlowMode", 2},
	}))

	actions = append(actions, action("conditional", plistDict{
		{"GroupingIdentifier", condGroup},
		{"WFControlFlowMode", 1},
	}))
	actions = append(actions, action("exit", plistDict{}))
	actions = append(actions, action("conditional", plistDict{
		{"GroupingIdentifier", condGroup},
		{"WFControlFlowMode", 2},
	}))

	actions = append(actions, action("repeat.count", plistDict{
		{"GroupingIdentifier", repeatGroup},
		{"WFControlFlowMode", 2},
		{"UUID", newUUID()},
	}))

	workflow := plistDict{
		{"WFWorkflowName", cfg.Name},
		{"WFWorkflowActions", actions},
		{"WFWorkflowClientVersion", "2700.0.4"},
		{"WFWorkflowMinimumClientVersion", 900},
		{"WFWorkflowMinimumClientVersionString", "900"},
		{"WFWorkflowIcon", plistDict{
			{"WFWorkflowIconGlyphNumber", 59834},
			{"WFWorkflowIconStartColor", 431817727},
		}},
		{"WFWorkflowInputContentItemClasses", []any{}},
		{"WFWorkflowOutputContentItemClasses", []any{}},
		{"WFWorkflowTypes", []any{}},
		{"WFWorkflowHasOutputFallback", false},
	}

	return encodePlist(workflow)
}

// WriteUnsigned builds the XML shortcut plist and writes it to outPath.
func WriteUnsigned(cfg Config, outPath string) error {
	data, err := Build(cfg)
	if err != nil {
		return fmt.Errorf("build shortcut plist: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(outPath), 0o755); err != nil {
		return fmt.Errorf("create output directory: %w", err)
	}
	if err := os.WriteFile(outPath, data, 0o644); err != nil {
		return fmt.Errorf("write unsigned shortcut %q: %w", outPath, err)
	}
	return nil
}

// WriteSigned builds the shortcut, converts it to binary plist via plutil, and signs it
// for sharing using macOS's `shortcuts sign --mode anyone`.
func WriteSigned(ctx context.Context, cfg Config, outPath string) error {
	xmlData, err := Build(cfg)
	if err != nil {
		return fmt.Errorf("build shortcut plist: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(outPath), 0o755); err != nil {
		return fmt.Errorf("create output directory: %w", err)
	}

	tmpDir, err := os.MkdirTemp("", "anvil-shortcut-*")
	if err != nil {
		return fmt.Errorf("create temp dir: %w", err)
	}
	defer os.RemoveAll(tmpDir)

	xmlPath := filepath.Join(tmpDir, "unsigned.plist")
	binPath := filepath.Join(tmpDir, "unsigned.shortcut")
	if err := os.WriteFile(xmlPath, xmlData, 0o600); err != nil {
		return fmt.Errorf("write temp XML plist: %w", err)
	}

	plutil := exec.CommandContext(ctx, "plutil", "-convert", "binary1", "-o", binPath, xmlPath)
	if out, err := plutil.CombinedOutput(); err != nil {
		return fmt.Errorf("plutil convert binary1: %w (%s)", err, strings.TrimSpace(string(out)))
	}

	sign := exec.CommandContext(ctx, "shortcuts", "sign", "--mode", "anyone", "--input", binPath, "--output", outPath)
	if out, err := sign.CombinedOutput(); err != nil {
		return fmt.Errorf("shortcuts sign: %w (%s)", err, strings.TrimSpace(string(out)))
	}
	return nil
}

func appendOptionalMetric(actions []any, readingID, dateValID, jsonKey, valueName, sampleType, unit string) []any {
	valAct, valID := dictionaryValue(jsonKey, readingID, "Reading", valueName)
	actions = append(actions, valAct)

	guard := newUUID()
	actions = append(actions, action("conditional", plistDict{
		{"GroupingIdentifier", guard},
		{"WFControlFlowMode", 0},
		{"WFCondition", 100},
		{"WFInput", plistDict{
			{"Type", "Variable"},
			{"Variable", attachment(actionOutput(valID, valueName))},
		}},
	}))
	actions = append(actions, action("health.quantity.log", plistDict{
		{"UUID", newUUID()},
		{"WFQuantitySampleType", sampleType},
		{"WFQuantitySampleQuantity", plistDict{
			{"Value", plistDict{
				{"Magnitude", actionOutput(valID, valueName)},
				{"Unit", unit},
			}},
			{"WFSerializationType", "WFQuantityFieldValue"},
		}},
		{"WFQuantitySampleDate", attachment(actionOutput(dateValID, "Date"))},
	}))
	actions = append(actions, action("conditional", plistDict{
		{"GroupingIdentifier", guard},
		{"WFControlFlowMode", 2},
	}))
	return actions
}

func action(identifier string, params plistDict) plistDict {
	return plistDict{
		{"WFWorkflowActionIdentifier", "is.workflow.actions." + identifier},
		{"WFWorkflowActionParameters", params},
	}
}

func actionOutput(id, name string) plistDict {
	return plistDict{
		{"Type", "ActionOutput"},
		{"OutputUUID", id},
		{"OutputName", name},
	}
}

func attachment(ref plistDict) plistDict {
	return plistDict{
		{"Value", ref},
		{"WFSerializationType", "WFTextTokenAttachment"},
	}
}

func tokenString(parts ...any) plistDict {
	var text strings.Builder
	var refs plistDict
	utf16Offset := 0
	for _, p := range parts {
		switch v := p.(type) {
		case string:
			text.WriteString(v)
			utf16Offset += len(utf16.Encode([]rune(v)))
		case plistDict:
			refs = append(refs, plistEntry{
				key: fmt.Sprintf("{%d, 1}", utf16Offset),
				val: v,
			})
			text.WriteString(objectReplacementChar)
			utf16Offset++
		}
	}
	return plistDict{
		{"Value", plistDict{
			{"string", text.String()},
			{"attachmentsByRange", refs},
		}},
		{"WFSerializationType", "WFTextTokenString"},
	}
}

func textAction(value any, name string) (plistDict, string) {
	id := newUUID()
	return action("gettext", plistDict{
		{"UUID", id},
		{"CustomOutputName", name},
		{"WFTextActionText", value},
	}), id
}

func dictionaryValue(key, sourceID, sourceName, name string) (plistDict, string) {
	id := newUUID()
	return action("getvalueforkey", plistDict{
		{"UUID", id},
		{"CustomOutputName", name},
		{"WFDictionaryKey", key},
		{"WFInput", attachment(actionOutput(sourceID, sourceName))},
	}), id
}

func httpHeaders(auth plistDict) plistDict {
	return plistDict{
		{"Value", plistDict{
			{"WFDictionaryFieldValueItems", []any{
				plistDict{
					{"WFItemType", 0},
					{"WFKey", tokenString("Authorization")},
					{"WFValue", tokenString("Basic ", auth)},
				},
			}},
		}},
		{"WFSerializationType", "WFDictionaryFieldValue"},
	}
}

func newUUID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(fmt.Errorf("generate uuid: %w", err))
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%08X-%04X-%04X-%04X-%012X",
		b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

func encodePlist(root plistDict) ([]byte, error) {
	var buf bytes.Buffer
	buf.WriteString(`<?xml version="1.0" encoding="UTF-8"?>` + "\n")
	buf.WriteString(`<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">` + "\n")
	buf.WriteString(`<plist version="1.0">` + "\n")
	if err := writePlistValue(&buf, root, 0); err != nil {
		return nil, err
	}
	buf.WriteString("</plist>\n")
	return buf.Bytes(), nil
}

func writePlistValue(buf *bytes.Buffer, v any, depth int) error {
	indent := strings.Repeat("\t", depth)
	switch val := v.(type) {
	case plistDict:
		if len(val) == 0 {
			buf.WriteString(indent + "<dict/>\n")
			return nil
		}
		buf.WriteString(indent + "<dict>\n")
		for _, e := range val {
			buf.WriteString(indent + "\t<key>")
			if err := xml.EscapeText(buf, []byte(e.key)); err != nil {
				return err
			}
			buf.WriteString("</key>\n")
			if err := writePlistValue(buf, e.val, depth+1); err != nil {
				return err
			}
		}
		buf.WriteString(indent + "</dict>\n")
	case []any:
		if len(val) == 0 {
			buf.WriteString(indent + "<array/>\n")
			return nil
		}
		buf.WriteString(indent + "<array>\n")
		for _, item := range val {
			if err := writePlistValue(buf, item, depth+1); err != nil {
				return err
			}
		}
		buf.WriteString(indent + "</array>\n")
	case string:
		buf.WriteString(indent + "<string>")
		if err := xml.EscapeText(buf, []byte(val)); err != nil {
			return err
		}
		buf.WriteString("</string>\n")
	case int:
		fmt.Fprintf(buf, "%s<integer>%d</integer>\n", indent, val)
	case bool:
		if val {
			buf.WriteString(indent + "<true/>\n")
		} else {
			buf.WriteString(indent + "<false/>\n")
		}
	default:
		return fmt.Errorf("unsupported plist value type %T", v)
	}
	return nil
}
