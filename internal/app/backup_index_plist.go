package app

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"strconv"
	"strings"
	"time"

	"iosbackup/internal/bplist"
	"iosbackup/internal/i18n"
)

const cmdPlistutil = "/usr/local/bin/plistutil"

// plistReadLimit 仅约束单个 plist 的解析输入和转换输出。
type plistReadLimit int

func (app *application) plistLimit() plistReadLimit {
	return plistReadLimit(app.runtimeConfig.PlistMaxMiB << 20)
}

var errPlistTooLarge = fmt.Errorf("%w: plist exceeds parsing budget", errBackupIndexLimit)

type plistLimitError struct {
	file  string
	limit plistReadLimit
}

func (e *plistLimitError) Error() string {
	return fmt.Sprintf("%s: %s (%d MiB)", e.file, errPlistTooLarge, e.limit>>20)
}
func (e *plistLimitError) Unwrap() error { return errPlistTooLarge }

type backupPlistConverter func(context.Context, []byte) ([]byte, error)

func (limit plistReadLimit) parseBackupPlist(ctx context.Context, data []byte, converter backupPlistConverter) (map[string]any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(data) > int(limit) {
		return nil, indexReadError(i18n.BackupIndexLimit, errPlistTooLarge, nil)
	}
	if bytes.HasPrefix(data, []byte("bplist00")) {
		if converter == nil {
			return limit.parseBackupBinaryPlistReaderAt(ctx, bytes.NewReader(data), int64(len(data)), nil)
		}
		var err error
		data, err = converter(ctx, data)
		if err != nil {
			return nil, err
		}
		if len(data) > int(limit) {
			return nil, indexReadError(i18n.BackupIndexLimit, errPlistTooLarge, nil)
		}
	}
	p := backupPlistXML{ctx: ctx, decoder: xml.NewDecoder(bytes.NewReader(data))}
	token, err := p.next()
	if err != nil {
		return nil, plistCorrupt(err)
	}
	start, ok := token.(xml.StartElement)
	if !ok || start.Name.Local != "plist" {
		return nil, plistCorrupt(errors.New("expected plist root"))
	}
	token, err = p.next()
	if err != nil {
		return nil, plistCorrupt(err)
	}
	start, ok = token.(xml.StartElement)
	if !ok || start.Name.Local != "dict" {
		return nil, plistCorrupt(errors.New("expected plist dictionary"))
	}
	value, err := p.value(start, 1)
	if err != nil {
		return nil, plistCorrupt(err)
	}
	token, err = p.next()
	if err != nil {
		return nil, plistCorrupt(err)
	}
	end, ok := token.(xml.EndElement)
	if !ok || end.Name.Local != "plist" {
		return nil, plistCorrupt(errors.New("expected plist end"))
	}
	if _, err = p.next(); !errors.Is(err, io.EOF) {
		return nil, plistCorrupt(errors.New("trailing plist content"))
	}
	return value.(map[string]any), nil
}

func plistCorrupt(err error) error {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, errBackupIndexLimit) {
		return err
	}
	return indexReadError(i18n.BackupIndexCorrupt, errBackupIndexCorrupt, err)
}

type backupPlistXML struct {
	ctx     context.Context
	decoder *xml.Decoder
}

func (p *backupPlistXML) next() (xml.Token, error) {
	for {
		if err := p.ctx.Err(); err != nil {
			return nil, err
		}
		token, err := p.decoder.Token()
		if err != nil {
			return nil, err
		}
		switch t := token.(type) {
		case xml.CharData:
			if strings.TrimSpace(string(t)) != "" {
				return nil, errors.New("unexpected plist text")
			}
		case xml.Comment, xml.ProcInst, xml.Directive:
		default:
			return token, nil
		}
	}
}
func (p *backupPlistXML) text(start xml.StartElement) (string, error) {
	var value strings.Builder
	for {
		if err := p.ctx.Err(); err != nil {
			return "", err
		}
		token, err := p.decoder.Token()
		if err != nil {
			return "", err
		}
		switch t := token.(type) {
		case xml.CharData:
			value.Write(t)
		case xml.Comment:
		case xml.EndElement:
			if t.Name != start.Name {
				return "", errors.New("mismatched plist element")
			}
			return value.String(), nil
		default:
			return "", errors.New("unexpected nested scalar")
		}
	}
}
func (p *backupPlistXML) value(start xml.StartElement, depth int) (any, error) {
	if depth > 32 {
		return nil, indexReadError(i18n.BackupIndexLimit, errBackupIndexLimit, nil)
	}
	switch start.Name.Local {
	case "dict":
		values := map[string]any{}
		for {
			token, err := p.next()
			if err != nil {
				return nil, err
			}
			if end, ok := token.(xml.EndElement); ok {
				if end.Name != start.Name {
					return nil, errors.New("mismatched dictionary end")
				}
				return values, nil
			}
			keyStart, ok := token.(xml.StartElement)
			if !ok || keyStart.Name.Local != "key" {
				return nil, errors.New("expected dictionary key")
			}
			key, err := p.text(keyStart)
			if err != nil {
				return nil, err
			}
			if _, exists := values[key]; exists {
				return nil, errors.New("duplicate dictionary key")
			}
			token, err = p.next()
			if err != nil {
				return nil, err
			}
			valueStart, ok := token.(xml.StartElement)
			if !ok {
				return nil, errors.New("dictionary value missing")
			}
			value, err := p.value(valueStart, depth+1)
			if err != nil {
				return nil, err
			}
			values[key] = value
		}
	case "array":
		values := []any{}
		for {
			token, err := p.next()
			if err != nil {
				return nil, err
			}
			if end, ok := token.(xml.EndElement); ok {
				if end.Name != start.Name {
					return nil, errors.New("mismatched array end")
				}
				return values, nil
			}
			start, ok := token.(xml.StartElement)
			if !ok {
				return nil, errors.New("expected array value")
			}
			value, err := p.value(start, depth+1)
			if err != nil {
				return nil, err
			}
			values = append(values, value)
		}
	default:
		text, err := p.text(start)
		if err != nil {
			return nil, err
		}
		switch start.Name.Local {
		case "string":
			return text, nil
		case "true", "false":
			if strings.TrimSpace(text) != "" {
				return nil, errors.New("invalid boolean")
			}
			return start.Name.Local == "true", nil
		case "integer":
			value, err := strconv.ParseInt(strings.TrimSpace(text), 10, 64)
			if err == nil {
				return value, nil
			}
			return strconv.ParseUint(strings.TrimSpace(text), 10, 64)
		case "real":
			value, err := strconv.ParseFloat(strings.TrimSpace(text), 64)
			if err == nil && (math.IsNaN(value) || math.IsInf(value, 0)) {
				err = errors.New("nonfinite real")
			}
			return value, err
		case "date":
			return time.Parse(time.RFC3339, strings.TrimSpace(text))
		case "data":
			return base64.StdEncoding.DecodeString(strings.Join(strings.Fields(text), ""))
		default:
			return nil, errors.New("unsupported plist element")
		}
	}
}

func (limit plistReadLimit) binaryPlistLimits() bplist.Limits {
	budget := int64(limit)
	if budget <= 0 {
		budget = 1 << 20
	}
	// 低预算配置（如 IOSBK_PLIST_MAX_MIB=1）下，单个合法 <1 MiB 的二进制 plist 仍可能包含较多
	// 节点与 Go map 结构记账开销；保持输入文件上限与 Blob/String 载荷上限严格等于 budget，
	// 仅给结构总分配留出至少 2 MiB 下限，避免比旧版 plistutil 1 MiB XML 路径更早触发误报超限。
	allocBudget := max(budget, int64(2<<20))
	return bplist.Limits{
		MaxObjects:      250_000,
		MaxDepth:        32,
		MaxVisitedNodes: 250_000,
		MaxRefEdges:     500_000,
		MaxBlobBytes:    budget,
		MaxStringBytes:  budget,
		MaxAllocBytes:   allocBudget,
	}
}

const uidMapAllocCost int64 = 256

func (limit plistReadLimit) parseBackupBinaryPlistReaderAt(ctx context.Context, r io.ReaderAt, size int64, skipKeys map[string]struct{}) (map[string]any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	lim := limit.binaryPlistLimits()
	doc, err := bplist.Open(r, size, lim)
	if err != nil {
		return nil, mapBinaryPlistError(err)
	}
	values, stats, err := doc.DecodeRootDictWithStats(ctx, skipKeys)
	if err != nil {
		return nil, mapBinaryPlistError(err)
	}
	remaining := lim.MaxAllocBytes - stats.AllocBytes
	if remaining < 0 {
		remaining = 0
	}
	visited := 0
	normalized, err := normalizeBinaryPlistValue(ctx, values, 1, &remaining, &visited)
	if err != nil {
		return nil, mapBinaryPlistError(err)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	dict, ok := normalized.(map[string]any)
	if !ok {
		return nil, plistCorrupt(errors.New("expected plist dictionary"))
	}
	return dict, nil
}

// normalizeBinaryPlistValue aligns bplist00 decoded Go types with the XML plist parser:
//   - CF$UID becomes {"CF$UID": int64|uint64} (matching plistutil -f xml), charged against
//     the remaining allocation budget before creating each map.
//   - bplist null (0x00) is rejected because XML property lists cannot represent null.
//   - time.Time outside RFC 3339 / JSON-serializable years [0000, 9999] is rejected so
//     downstream index publication cannot fail on json.Marshal.
func normalizeBinaryPlistValue(ctx context.Context, value any, depth int, remaining *int64, visited *int) (any, error) {
	if depth > 32 {
		return nil, bplist.ErrDepthLimitExceeded
	}
	if (*visited)&0xff == 0 {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	*visited++

	switch v := value.(type) {
	case nil:
		return nil, fmt.Errorf("%w: XML-incompatible null object", bplist.ErrInvalidPlist)
	case bool, string, []byte, int64, uint64, float64:
		return v, nil
	case time.Time:
		// Require dates to stay within RFC 3339 / JSON-serializable years [0000, 9999]
		// across all valid IANA timezones (UTC-14..UTC+14, including Asia/Shanghai).
		if v.Add(-14*time.Hour).Year() < 0 || v.Add(14*time.Hour).Year() > 9999 {
			return nil, fmt.Errorf("%w: date %v outside RFC3339 timezone-safe year range", bplist.ErrNonFiniteFloat, v)
		}
		return v, nil
	case bplist.UID:
		// Expanding CF$UID into {"CF$UID": int} adds a child integer node at depth+1;
		// enforce the same depth <= 32 limit as the XML parser.
		if depth+1 > 32 {
			return nil, bplist.ErrDepthLimitExceeded
		}
		if *remaining < uidMapAllocCost {
			return nil, fmt.Errorf("%w: CF$UID normalization exceeds memory budget", bplist.ErrSizeLimitExceeded)
		}
		*remaining -= uidMapAllocCost
		if uint64(v) <= math.MaxInt64 {
			return map[string]any{"CF$UID": int64(v)}, nil
		}
		return map[string]any{"CF$UID": uint64(v)}, nil
	case []any:
		for i := range v {
			elem, err := normalizeBinaryPlistValue(ctx, v[i], depth+1, remaining, visited)
			if err != nil {
				return nil, err
			}
			v[i] = elem
		}
		return v, nil
	case map[string]any:
		for k, elem := range v {
			norm, err := normalizeBinaryPlistValue(ctx, elem, depth+1, remaining, visited)
			if err != nil {
				return nil, err
			}
			v[k] = norm
		}
		return v, nil
	default:
		return nil, fmt.Errorf("%w: unsupported binary plist value type %T", bplist.ErrInvalidPlist, value)
	}
}

func mapBinaryPlistError(err error) error {
	switch {
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return err
	case errors.Is(err, bplist.ErrSizeLimitExceeded):
		return indexReadError(i18n.BackupIndexLimit, errPlistTooLarge, nil)
	case errors.Is(err, bplist.ErrLimitExceeded):
		return indexReadError(i18n.BackupIndexLimit, errBackupIndexLimit, nil)
	case errors.Is(err, bplist.ErrInvalidPlist),
		errors.Is(err, bplist.ErrCycleDetected),
		errors.Is(err, bplist.ErrDuplicateKey),
		errors.Is(err, bplist.ErrIntegerOverflow),
		errors.Is(err, bplist.ErrNonFiniteFloat),
		errors.Is(err, bplist.ErrInvalidArchiver),
		errors.Is(err, bplist.ErrUIDOutOfRange),
		errors.Is(err, bplist.ErrInvalidMBFile):
		return plistCorrupt(err)
	default:
		// Preserve underlying storage I/O failures (e.g. EIO, permission errors) so
		// backupCheckError reports unavailable/read_failed rather than metadata_invalid.
		return err
	}
}

func (limit plistReadLimit) convertBackupBinaryPlist(ctx context.Context, data []byte) ([]byte, error) {
	return limit.convertBackupBinaryPlistCommand(ctx, cmdPlistutil, data)
}
func (limit plistReadLimit) convertBackupBinaryPlistCommand(ctx context.Context, binary string, data []byte) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	cmdCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	// 参数依据固定版本 libplist tools/plistutil.c；输入输出均走管道，不写备份目录。
	cmd := newExecCmd(cmdCtx, binary, "-f", "xml", "-i", "-", "-o", "-")
	cmd.SetGracefulCancel(time.Second)
	cmd.cmd.Stdin = bytes.NewReader(data)
	output := &backupPlistOutput{cancel: cancel, limit: limit}
	cmd.SetStdout(output)
	stderr := newTailBuffer(maxCommandErrorBytes)
	cmd.SetStderr(stderr)
	err := cmd.Run()
	if output.exceeded {
		return nil, indexReadError(i18n.BackupIndexLimit, errPlistTooLarge, nil)
	}
	if cmdCtx.Err() != nil {
		return nil, cmdCtx.Err()
	}
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, os.ErrPermission) {
		return nil, indexReadError(i18n.BackupIndexUnavailable, errBackupIndexUnavailable, err)
	}
	if err != nil {
		return nil, indexReadError(i18n.BackupIndexCorrupt, errBackupIndexCorrupt, fmt.Errorf("plistutil conversion failed: %w (%s)", err, strings.TrimSpace(stderr.String())))
	}
	return output.Bytes(), nil
}

type backupPlistOutput struct {
	limit    plistReadLimit
	buffer   bytes.Buffer
	cancel   context.CancelFunc
	exceeded bool
}

func (b *backupPlistOutput) Write(p []byte) (int, error) {
	if len(p) > int(b.limit)-b.buffer.Len() {
		b.exceeded = true
		b.cancel()
		return 0, errBackupIndexLimit
	}
	return b.buffer.Write(p)
}

func (b *backupPlistOutput) Bytes() []byte { return b.buffer.Bytes() }
