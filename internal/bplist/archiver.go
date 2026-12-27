package bplist

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
)

const (
	nsKeyedArchiverName    = "NSKeyedArchiver"
	nsKeyedArchiverVersion = 100000
	nsNullSentinel         = "$null"
	mbFileClassName        = "MBFile"
)

// Archiver provides lazy, bounded resolution over an NSKeyedArchiver bplist00 document.
//
// Two reference spaces are kept strictly separate:
//   - bplist00 object-table indices (objIndex) locate raw bplist objects via the trailer offset table.
//   - NSKeyedArchiver CF$UID values (UID) index into the $objects array; every UID is bounds-checked
//     against objectsCount and cycle-checked independently via visitingUIDs.
//
// The root object is always resolved via $top.root and never assumed to be $objects[1].
type Archiver struct {
	doc            *Document
	baseStats      DecodeStats // Snapshot of budget consumed by OpenArchiver; each DecodeMBFile starts fresh from this snapshot
	archiveRootRef objIndex
	objectsArrRef  objIndex
	rootUID        UID
	objectsBase    uint64
	objectsCount   uint64
	zeroIsNull     bool
}

type archiverDecodeCtx struct {
	a            *Archiver
	state        *decodeState
	visitingUIDs map[UID]bool
}

// isPassthroughError reports errors whose exact identity must never be masked by
// ErrInvalidArchiver / ErrInvalidMBFile wrappers (cancellation, limits, cycles, UID bounds,
// and underlying storage I/O failures).
func isPassthroughError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) ||
		errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, ErrLimitExceeded) ||
		errors.Is(err, ErrCycleDetected) ||
		errors.Is(err, ErrUIDOutOfRange) {
		return true
	}
	// Preserve non-bplist underlying I/O errors directly.
	if !errors.Is(err, ErrInvalidPlist) &&
		!errors.Is(err, ErrDuplicateKey) &&
		!errors.Is(err, ErrIntegerOverflow) &&
		!errors.Is(err, ErrNonFiniteFloat) &&
		!errors.Is(err, ErrInvalidArchiver) &&
		!errors.Is(err, ErrInvalidMBFile) {
		return true
	}
	return false
}

func wrapArchiveFormatErr(base error, msg string, err error) error {
	if isPassthroughError(err) {
		return err
	}
	return fmt.Errorf("%w: %s: %w", base, msg, err)
}

// OpenArchiver validates the NSKeyedArchiver envelope ($archiver, $version, $top.root, $objects)
// lazily without decoding unrelated $objects entries (such as ExtendedAttributes).
func OpenArchiver(ctx context.Context, doc *Document) (*Archiver, error) {
	if doc == nil {
		return nil, ErrInvalidArchiver
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	state := newDecodeState(doc.limits)
	rootRefs, err := doc.readDictRefs(ctx, state, doc.topObject, 1)
	if err != nil {
		return nil, wrapArchiveFormatErr(ErrInvalidArchiver, "root is not a dictionary", err)
	}
	// Retain outer archive root in state.visiting throughout envelope validation so
	// $top, $objects, $archiver, or $version referencing back to doc.topObject fail with ErrCycleDetected.
	state.visiting[doc.topObject] = true
	defer delete(state.visiting, doc.topObject)

	archRef, ok := rootRefs["$archiver"]
	if !ok {
		return nil, fmt.Errorf("%w: missing $archiver", ErrInvalidArchiver)
	}
	archVal, err := doc.decodeObject(ctx, state, archRef, 2)
	if err != nil {
		return nil, err
	}
	if archStr, ok := archVal.(string); !ok || archStr != nsKeyedArchiverName {
		return nil, fmt.Errorf("%w: unexpected $archiver %T", ErrInvalidArchiver, archVal)
	}

	verRef, ok := rootRefs["$version"]
	if !ok {
		return nil, fmt.Errorf("%w: missing $version", ErrInvalidArchiver)
	}
	verVal, err := doc.decodeObject(ctx, state, verRef, 2)
	if err != nil {
		return nil, err
	}
	if verInt, ok := verVal.(int64); !ok || verInt != nsKeyedArchiverVersion {
		return nil, fmt.Errorf("%w: unexpected $version %v", ErrInvalidArchiver, verVal)
	}

	objectsRef, ok := rootRefs["$objects"]
	if !ok {
		return nil, fmt.Errorf("%w: missing $objects", ErrInvalidArchiver)
	}
	if state.visiting[objectsRef] {
		return nil, fmt.Errorf("%w: $objects references archive root %d", ErrCycleDetected, objectsRef)
	}
	objectsBase, objectsCount, err := doc.readArrayBounds(ctx, state, objectsRef, 2)
	if err != nil {
		return nil, wrapArchiveFormatErr(ErrInvalidArchiver, "invalid $objects", err)
	}
	if objectsCount == 0 {
		return nil, fmt.Errorf("%w: empty $objects array", ErrInvalidArchiver)
	}
	state.visiting[objectsRef] = true
	defer delete(state.visiting, objectsRef)

	topRef, ok := rootRefs["$top"]
	if !ok {
		return nil, fmt.Errorf("%w: missing $top", ErrInvalidArchiver)
	}
	topDictRefs, err := doc.readDictRefs(ctx, state, topRef, 2)
	if err != nil {
		return nil, wrapArchiveFormatErr(ErrInvalidArchiver, "invalid $top", err)
	}
	rootFieldRef, ok := topDictRefs["root"]
	if !ok {
		return nil, fmt.Errorf("%w: missing $top.root", ErrInvalidArchiver)
	}
	rootUIDVal, err := doc.decodeObject(ctx, state, rootFieldRef, 3)
	if err != nil {
		return nil, err
	}
	rootUID, ok := rootUIDVal.(UID)
	if !ok {
		return nil, fmt.Errorf("%w: $top.root must be CF$UID, got %T", ErrInvalidArchiver, rootUIDVal)
	}
	if uint64(rootUID) >= objectsCount {
		return nil, fmt.Errorf("%w: $top.root UID %d >= %d", ErrUIDOutOfRange, rootUID, objectsCount)
	}

	a := &Archiver{
		doc:            doc,
		archiveRootRef: doc.topObject,
		objectsArrRef:  objectsRef,
		rootUID:        rootUID,
		objectsBase:    objectsBase,
		objectsCount:   objectsCount,
	}

	// Check lazily whether $objects[0] is the standard 5-character "$null" placeholder
	// without materializing large non-null objects at index 0.
	zeroObjRef, err := a.objectRefForUID(state, 0)
	if err != nil {
		return nil, err
	}
	if state.visiting[zeroObjRef] {
		return nil, fmt.Errorf("%w: $objects[0] references archive ancestor %d", ErrCycleDetected, zeroObjRef)
	}
	zeroOff, err := doc.readObjectOffset(zeroObjRef)
	if err != nil {
		return nil, err
	}
	zeroMarker, zeroLen, _, err := doc.readMarkerAndLength(zeroOff)
	if err != nil {
		return nil, err
	}
	if (zeroMarker>>4 == 0x5 || zeroMarker>>4 == 0x6) && zeroLen == uint64(len(nsNullSentinel)) {
		zeroVal, err := doc.decodeObject(ctx, state, zeroObjRef, 3)
		if err != nil {
			return nil, err
		}
		if s, ok := zeroVal.(string); ok && s == nsNullSentinel {
			a.zeroIsNull = true
		}
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}
	a.baseStats = state.stats()
	return a, nil
}

// RootUID returns the CF$UID declared in $top.root.
func (a *Archiver) RootUID() UID { return a.rootUID }

// ObjectsCount returns the number of entries in $objects.
func (a *Archiver) ObjectsCount() uint64 { return a.objectsCount }

// objectRefForUID translates an NSKeyedArchiver UID into its underlying bplist00 objIndex.
func (a *Archiver) objectRefForUID(state *decodeState, uid UID) (objIndex, error) {
	if uint64(uid) >= a.objectsCount {
		return 0, fmt.Errorf("%w: UID %d >= %d", ErrUIDOutOfRange, uid, a.objectsCount)
	}
	if err := state.chargeEdges(1); err != nil {
		return 0, err
	}
	pos := a.objectsBase + uint64(uid)*uint64(a.doc.objectRefSize)
	return a.doc.readRefAt(pos)
}

func (a *Archiver) newDecodeCtx() *archiverDecodeCtx {
	st := newDecodeState(a.doc.limits)
	st.visitedNodes = a.baseStats.VisitedNodes
	st.refEdges = a.baseStats.RefEdges
	st.blobBytes = a.baseStats.BlobBytes
	st.stringBytes = a.baseStats.StringBytes
	st.allocBytes = a.baseStats.AllocBytes
	return &archiverDecodeCtx{
		a:            a,
		state:        st,
		visitingUIDs: make(map[UID]bool, 8),
	}
}

func (a *Archiver) isNullUID(uid UID) bool {
	return uid == 0 && a.zeroIsNull
}

// MBFileMeta holds the lazily decoded metadata fields from an iOS Manifest.db Files.file
// NSKeyedArchiver MBFile blob.
//
// Presence and field-naming semantics:
//   - Pointer integer fields (*int64, *uint32, *uint64) distinguish an absent/$null field
//     (nil) from an explicit zero value (e.g., *Size == 0 for a 0-byte regular file).
//   - HasEncryptionKey/EncryptionKey and HasDigest/Digest distinguish absent (Has*=false),
//     present-empty (Has*=true, len==0), and present-non-empty, while invalid types fail
//     with ErrInvalidMBFile.
//   - UserID and GroupID preserve Darwin's unsigned 32-bit uid_t/gid_t bit pattern:
//     Apple MobileBackup may archive high-bit IDs (such as nobody/nogroup = 4294967294)
//     as signed 32-bit integers (-2); values in [math.MinInt32, math.MaxUint32] are converted
//     via two's-complement uint32(v). Callers performing restore/chown must handle special IDs
//     (e.g. 0xFFFFFFFF) explicitly rather than treating them as regular accounts.
//   - BSDFlags holds macOS/iOS BSD file flags (stat.st_flags, stored under key "Flags" in
//     MBFile). It is strictly distinct from SQLite Manifest.db Files.flags (1=file, 2=dir,
//     4=symlink) and must never be conflated with file type classification.
type MBFileMeta struct {
	Size             *int64
	Mode             *int64
	Birth            *int64
	LastModified     *int64
	LastStatusChange *int64
	UserID           *uint32
	GroupID          *uint32
	InodeNumber      *uint64
	ProtectionClass  *uint32
	BSDFlags         *uint32

	HasRelativePath bool
	RelativePath    string

	HasTarget bool
	Target    string

	HasEncryptionKey bool
	EncryptionKey    []byte

	HasDigest bool
	Digest    []byte
}

// DecodeMBFile lazily decodes an iOS Manifest.db Files.file NSKeyedArchiver blob.
// Unrequested heavy fields such as ExtendedAttributes are never read or materialized.
func DecodeMBFile(ctx context.Context, blob []byte, lim Limits) (MBFileMeta, error) {
	return DecodeMBFileReaderAt(ctx, bytes.NewReader(blob), int64(len(blob)), lim)
}

// DecodeMBFileReaderAt lazily decodes an MBFile NSKeyedArchiver archive from an io.ReaderAt.
func DecodeMBFileReaderAt(ctx context.Context, r io.ReaderAt, size int64, lim Limits) (MBFileMeta, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return MBFileMeta{}, err
	}
	lim = lim.normalizedWith(DefaultMBFileLimits())
	doc, err := Open(r, size, lim)
	if err != nil {
		return MBFileMeta{}, err
	}
	arch, err := OpenArchiver(ctx, doc)
	if err != nil {
		return MBFileMeta{}, err
	}
	return arch.DecodeMBFile(ctx)
}

// DecodeMBFile lazily extracts MBFileMeta starting from $top.root using a fresh per-call
// budget state initialized from the OpenArchiver snapshot, so repeated calls or retries
// never accumulate stale counters.
func (a *Archiver) DecodeMBFile(ctx context.Context) (MBFileMeta, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return MBFileMeta{}, err
	}
	if a.isNullUID(a.rootUID) {
		return MBFileMeta{}, fmt.Errorf("%w: $top.root points to $null", ErrInvalidMBFile)
	}
	dc := a.newDecodeCtx()
	dc.visitingUIDs[a.rootUID] = true
	defer delete(dc.visitingUIDs, a.rootUID)

	// Retain outer archive root and $objects array in bplist active-ancestor tracking
	// so $objects entries pointing back to the envelope fail with ErrCycleDetected.
	dc.state.visiting[a.archiveRootRef] = true
	dc.state.visiting[a.objectsArrRef] = true
	defer func() {
		delete(dc.state.visiting, a.archiveRootRef)
		delete(dc.state.visiting, a.objectsArrRef)
	}()

	rootObjRef, err := a.objectRefForUID(dc.state, a.rootUID)
	if err != nil {
		return MBFileMeta{}, err
	}
	fields, err := a.doc.readDictRefs(ctx, dc.state, rootObjRef, 3)
	if err != nil {
		return MBFileMeta{}, wrapArchiveFormatErr(ErrInvalidMBFile, "root MBFile is not a dictionary", err)
	}
	dc.state.visiting[rootObjRef] = true
	defer delete(dc.state.visiting, rootObjRef)

	// When $class is declared on the root object, validate that it resolves to a class
	// descriptor whose $classname or $classes inheritance chain includes MBFile.
	// Minimal fixtures without $class remain accepted.
	if classRef, ok := fields["$class"]; ok {
		if err := dc.validateMBFileClass(ctx, classRef, 4); err != nil {
			return MBFileMeta{}, err
		}
	}

	var meta MBFileMeta

	if ref, ok := fields["Size"]; ok {
		v, present, err := dc.resolveOptionalNonNegInt64(ctx, ref, "Size", 4)
		if err != nil {
			return MBFileMeta{}, err
		}
		if present {
			meta.Size = &v
		}
	}
	if ref, ok := fields["Mode"]; ok {
		v, present, err := dc.resolveOptionalInt64(ctx, ref, "Mode", 4)
		if err != nil {
			return MBFileMeta{}, err
		}
		if present {
			meta.Mode = &v
		}
	}
	if ref, ok := fields["Birth"]; ok {
		v, present, err := dc.resolveOptionalInt64(ctx, ref, "Birth", 4)
		if err != nil {
			return MBFileMeta{}, err
		}
		if present {
			meta.Birth = &v
		}
	}
	if ref, ok := fields["LastModified"]; ok {
		v, present, err := dc.resolveOptionalInt64(ctx, ref, "LastModified", 4)
		if err != nil {
			return MBFileMeta{}, err
		}
		if present {
			meta.LastModified = &v
		}
	}
	if ref, ok := fields["LastStatusChange"]; ok {
		v, present, err := dc.resolveOptionalInt64(ctx, ref, "LastStatusChange", 4)
		if err != nil {
			return MBFileMeta{}, err
		}
		if present {
			meta.LastStatusChange = &v
		}
	}
	if ref, ok := fields["UserID"]; ok {
		v, present, err := dc.resolveOptionalUnixID(ctx, ref, "UserID", 4)
		if err != nil {
			return MBFileMeta{}, err
		}
		if present {
			meta.UserID = &v
		}
	}
	if ref, ok := fields["GroupID"]; ok {
		v, present, err := dc.resolveOptionalUnixID(ctx, ref, "GroupID", 4)
		if err != nil {
			return MBFileMeta{}, err
		}
		if present {
			meta.GroupID = &v
		}
	}
	if ref, ok := fields["InodeNumber"]; ok {
		v, present, err := dc.resolveOptionalUint64(ctx, ref, "InodeNumber", 4)
		if err != nil {
			return MBFileMeta{}, err
		}
		if present {
			meta.InodeNumber = &v
		}
	}
	if ref, ok := fields["ProtectionClass"]; ok {
		v, present, err := dc.resolveOptionalUint32(ctx, ref, "ProtectionClass", 4)
		if err != nil {
			return MBFileMeta{}, err
		}
		if present {
			meta.ProtectionClass = &v
		}
	}
	// MBFile "Flags" is BSD stat.st_flags, stored in BSDFlags to prevent confusion with SQLite Files.flags.
	if ref, ok := fields["Flags"]; ok {
		v, present, err := dc.resolveOptionalUint32(ctx, ref, "Flags", 4)
		if err != nil {
			return MBFileMeta{}, err
		}
		if present {
			meta.BSDFlags = &v
		}
	}

	if ref, ok := fields["RelativePath"]; ok {
		s, present, err := dc.resolveOptionalString(ctx, ref, "RelativePath", 4)
		if err != nil {
			return MBFileMeta{}, err
		}
		if present {
			meta.HasRelativePath = true
			meta.RelativePath = s
		}
	}
	if ref, ok := fields["Target"]; ok {
		s, present, err := dc.resolveOptionalString(ctx, ref, "Target", 4)
		if err != nil {
			return MBFileMeta{}, err
		}
		if present {
			meta.HasTarget = true
			meta.Target = s
		}
	}
	if ref, ok := fields["EncryptionKey"]; ok {
		b, present, err := dc.resolveOptionalData(ctx, ref, "EncryptionKey", 4)
		if err != nil {
			return MBFileMeta{}, err
		}
		if present {
			meta.HasEncryptionKey = true
			meta.EncryptionKey = b
		}
	}
	if ref, ok := fields["Digest"]; ok {
		b, present, err := dc.resolveOptionalData(ctx, ref, "Digest", 4)
		if err != nil {
			return MBFileMeta{}, err
		}
		if present {
			meta.HasDigest = true
			meta.Digest = b
		}
	}

	if err := ctx.Err(); err != nil {
		return MBFileMeta{}, err
	}
	return meta, nil
}

func (dc *archiverDecodeCtx) validateMBFileClass(ctx context.Context, classRef objIndex, depth int) error {
	a := dc.a
	classVal, err := a.doc.decodeObject(ctx, dc.state, classRef, depth)
	if err != nil {
		return err
	}
	uid, ok := classVal.(UID)
	if !ok {
		return fmt.Errorf("%w: $class must be CF$UID, got %T", ErrInvalidMBFile, classVal)
	}
	if a.isNullUID(uid) {
		return fmt.Errorf("%w: $class points to $null", ErrInvalidMBFile)
	}
	if dc.visitingUIDs[uid] {
		return fmt.Errorf("%w: $class UID %d", ErrCycleDetected, uid)
	}
	dc.visitingUIDs[uid] = true
	defer delete(dc.visitingUIDs, uid)

	classObjRef, err := a.objectRefForUID(dc.state, uid)
	if err != nil {
		return err
	}
	descRefs, err := a.doc.readDictRefs(ctx, dc.state, classObjRef, depth+1)
	if err != nil {
		return wrapArchiveFormatErr(ErrInvalidMBFile, "$class descriptor is not a dictionary", err)
	}
	dc.state.visiting[classObjRef] = true
	defer delete(dc.state.visiting, classObjRef)

	nameRef, ok := descRefs["$classname"]
	if !ok {
		return fmt.Errorf("%w: $class descriptor missing $classname", ErrInvalidMBFile)
	}
	nameVal, err := a.doc.decodeObject(ctx, dc.state, nameRef, depth+2)
	if err != nil {
		return err
	}
	className, ok := nameVal.(string)
	if !ok || className == "" {
		return fmt.Errorf("%w: $classname must be non-empty string", ErrInvalidMBFile)
	}
	if className == mbFileClassName {
		return nil
	}

	// Accept subclasses whose $classes hierarchy explicitly includes MBFile.
	if classesRef, ok := descRefs["$classes"]; ok {
		classesVal, err := a.doc.decodeObject(ctx, dc.state, classesRef, depth+2)
		if err != nil {
			return err
		}
		arr, ok := classesVal.([]any)
		if !ok {
			return fmt.Errorf("%w: $classes must be array", ErrInvalidMBFile)
		}
		for _, elem := range arr {
			s, ok := elem.(string)
			if !ok {
				return fmt.Errorf("%w: $classes element must be string", ErrInvalidMBFile)
			}
			if s == mbFileClassName {
				return nil
			}
		}
	}

	return fmt.Errorf("%w: root object class %q is not %s", ErrInvalidMBFile, className, mbFileClassName)
}

func (dc *archiverDecodeCtx) resolveOptionalInt64(ctx context.Context, ref objIndex, field string, depth int) (int64, bool, error) {
	a := dc.a
	if depth > a.doc.limits.MaxDepth {
		return 0, false, fmt.Errorf("%w: depth %d > %d", ErrDepthLimitExceeded, depth, a.doc.limits.MaxDepth)
	}
	val, err := a.doc.decodeObject(ctx, dc.state, ref, depth)
	if err != nil {
		return 0, false, err
	}
	switch v := val.(type) {
	case nil:
		return 0, false, nil
	case int64:
		return v, true, nil
	case uint64:
		return 0, false, fmt.Errorf("%w: %s value %d out of int64 range", ErrInvalidMBFile, field, v)
	case UID:
		if a.isNullUID(v) {
			return 0, false, nil
		}
		if dc.visitingUIDs[v] {
			return 0, false, fmt.Errorf("%w: archiver UID %d in %s", ErrCycleDetected, v, field)
		}
		dc.visitingUIDs[v] = true
		defer delete(dc.visitingUIDs, v)
		targetRef, err := a.objectRefForUID(dc.state, v)
		if err != nil {
			return 0, false, err
		}
		return dc.resolveOptionalInt64(ctx, targetRef, field, depth+1)
	default:
		return 0, false, fmt.Errorf("%w: %s must be integer, got %T", ErrInvalidMBFile, field, val)
	}
}

func (dc *archiverDecodeCtx) resolveOptionalNonNegInt64(ctx context.Context, ref objIndex, field string, depth int) (int64, bool, error) {
	v, ok, err := dc.resolveOptionalInt64(ctx, ref, field, depth)
	if err != nil || !ok {
		return 0, ok, err
	}
	if v < 0 {
		return 0, false, fmt.Errorf("%w: %s must be non-negative, got %d", ErrInvalidMBFile, field, v)
	}
	return v, true, nil
}

func (dc *archiverDecodeCtx) resolveOptionalUnixID(ctx context.Context, ref objIndex, field string, depth int) (uint32, bool, error) {
	v, ok, err := dc.resolveOptionalInt64(ctx, ref, field, depth)
	if err != nil || !ok {
		return 0, ok, err
	}
	if v < math.MinInt32 || v > math.MaxUint32 {
		return 0, false, fmt.Errorf("%w: %s value %d out of Unix ID range", ErrInvalidMBFile, field, v)
	}
	// MobileBackup may archive Darwin uid_t/gid_t (e.g. nobody/nogroup = -2) as signed int32;
	// preserve the original 32-bit unsigned bit pattern.
	return uint32(v), true, nil
}

func (dc *archiverDecodeCtx) resolveOptionalUint32(ctx context.Context, ref objIndex, field string, depth int) (uint32, bool, error) {
	v, ok, err := dc.resolveOptionalInt64(ctx, ref, field, depth)
	if err != nil || !ok {
		return 0, ok, err
	}
	if v < 0 || v > math.MaxUint32 {
		return 0, false, fmt.Errorf("%w: %s value %d out of uint32 range", ErrInvalidMBFile, field, v)
	}
	return uint32(v), true, nil
}

func (dc *archiverDecodeCtx) resolveOptionalUint64(ctx context.Context, ref objIndex, field string, depth int) (uint64, bool, error) {
	a := dc.a
	if depth > a.doc.limits.MaxDepth {
		return 0, false, fmt.Errorf("%w: depth %d > %d", ErrDepthLimitExceeded, depth, a.doc.limits.MaxDepth)
	}
	val, err := a.doc.decodeObject(ctx, dc.state, ref, depth)
	if err != nil {
		return 0, false, err
	}
	switch v := val.(type) {
	case nil:
		return 0, false, nil
	case int64:
		if v < 0 {
			return 0, false, fmt.Errorf("%w: %s must be non-negative, got %d", ErrInvalidMBFile, field, v)
		}
		return uint64(v), true, nil
	case uint64:
		return v, true, nil
	case UID:
		if a.isNullUID(v) {
			return 0, false, nil
		}
		if dc.visitingUIDs[v] {
			return 0, false, fmt.Errorf("%w: archiver UID %d in %s", ErrCycleDetected, v, field)
		}
		dc.visitingUIDs[v] = true
		defer delete(dc.visitingUIDs, v)
		targetRef, err := a.objectRefForUID(dc.state, v)
		if err != nil {
			return 0, false, err
		}
		return dc.resolveOptionalUint64(ctx, targetRef, field, depth+1)
	default:
		return 0, false, fmt.Errorf("%w: %s must be integer, got %T", ErrInvalidMBFile, field, val)
	}
}

// resolveOptionalData resolves an NSData / NSMutableData field (raw []byte, UID -> []byte,
// UID -> $null, or dict/UID -> {"NS.data": []byte | UID}). Used for both EncryptionKey and Digest.
func (dc *archiverDecodeCtx) resolveOptionalData(ctx context.Context, ref objIndex, field string, depth int) ([]byte, bool, error) {
	a := dc.a
	if depth > a.doc.limits.MaxDepth {
		return nil, false, fmt.Errorf("%w: depth %d > %d", ErrDepthLimitExceeded, depth, a.doc.limits.MaxDepth)
	}
	if dc.state.visiting[ref] {
		return nil, false, fmt.Errorf("%w: bplist object %d in %s", ErrCycleDetected, ref, field)
	}
	off, err := a.doc.readObjectOffset(ref)
	if err != nil {
		return nil, false, err
	}
	marker, _, _, err := a.doc.readMarkerAndLength(off)
	if err != nil {
		return nil, false, err
	}

	switch marker >> 4 {
	case 0x0:
		if marker == 0x00 {
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("%w: %s has invalid primitive marker 0x%02x", ErrInvalidMBFile, field, marker)

	case 0x4:
		val, err := a.doc.decodeObject(ctx, dc.state, ref, depth)
		if err != nil {
			return nil, false, err
		}
		b, ok := val.([]byte)
		if !ok {
			return nil, false, fmt.Errorf("%w: %s expected bytes, got %T", ErrInvalidMBFile, field, val)
		}
		return b, true, nil

	case 0x8:
		val, err := a.doc.decodeObject(ctx, dc.state, ref, depth)
		if err != nil {
			return nil, false, err
		}
		uid, ok := val.(UID)
		if !ok {
			return nil, false, fmt.Errorf("%w: %s expected CF$UID, got %T", ErrInvalidMBFile, field, val)
		}
		if a.isNullUID(uid) {
			return nil, false, nil
		}
		if dc.visitingUIDs[uid] {
			return nil, false, fmt.Errorf("%w: archiver UID %d in %s", ErrCycleDetected, uid, field)
		}
		dc.visitingUIDs[uid] = true
		defer delete(dc.visitingUIDs, uid)
		targetRef, err := a.objectRefForUID(dc.state, uid)
		if err != nil {
			return nil, false, err
		}
		return dc.resolveOptionalData(ctx, targetRef, field, depth+1)

	case 0xd:
		// NSMutableData / NSData archived wrapper: {"NS.data": <bytes or UID>, "$class": ...}
		dictRefs, err := a.doc.readDictRefs(ctx, dc.state, ref, depth)
		if err != nil {
			return nil, false, err
		}
		dataRef, ok := dictRefs["NS.data"]
		if !ok {
			return nil, false, fmt.Errorf("%w: %s dictionary missing NS.data", ErrInvalidMBFile, field)
		}
		dc.state.visiting[ref] = true
		defer delete(dc.state.visiting, ref)
		b, present, err := dc.resolveOptionalData(ctx, dataRef, field+".NS.data", depth+1)
		if err != nil {
			return nil, false, err
		}
		if !present {
			return nil, false, fmt.Errorf("%w: %s NS.data resolved to null", ErrInvalidMBFile, field)
		}
		return b, true, nil

	default:
		return nil, false, fmt.Errorf("%w: %s must be data, CF$UID, or NS.data dict (marker 0x%02x)", ErrInvalidMBFile, field, marker)
	}
}

// resolveOptionalString resolves an NSString / NSMutableString field (raw string, UID -> string,
// UID -> $null, or dict/UID -> {"NS.string": string | UID}). Used for RelativePath and Target.
func (dc *archiverDecodeCtx) resolveOptionalString(ctx context.Context, ref objIndex, field string, depth int) (string, bool, error) {
	a := dc.a
	if depth > a.doc.limits.MaxDepth {
		return "", false, fmt.Errorf("%w: depth %d > %d", ErrDepthLimitExceeded, depth, a.doc.limits.MaxDepth)
	}
	if dc.state.visiting[ref] {
		return "", false, fmt.Errorf("%w: bplist object %d in %s", ErrCycleDetected, ref, field)
	}
	off, err := a.doc.readObjectOffset(ref)
	if err != nil {
		return "", false, err
	}
	marker, _, _, err := a.doc.readMarkerAndLength(off)
	if err != nil {
		return "", false, err
	}

	switch marker >> 4 {
	case 0x0:
		if marker == 0x00 {
			return "", false, nil
		}
		return "", false, fmt.Errorf("%w: %s has invalid primitive marker 0x%02x", ErrInvalidMBFile, field, marker)

	case 0x5, 0x6:
		val, err := a.doc.decodeObject(ctx, dc.state, ref, depth)
		if err != nil {
			return "", false, err
		}
		s, ok := val.(string)
		if !ok {
			return "", false, fmt.Errorf("%w: %s expected string, got %T", ErrInvalidMBFile, field, val)
		}
		return s, true, nil

	case 0x8:
		val, err := a.doc.decodeObject(ctx, dc.state, ref, depth)
		if err != nil {
			return "", false, err
		}
		uid, ok := val.(UID)
		if !ok {
			return "", false, fmt.Errorf("%w: %s expected CF$UID, got %T", ErrInvalidMBFile, field, val)
		}
		if a.isNullUID(uid) {
			return "", false, nil
		}
		if dc.visitingUIDs[uid] {
			return "", false, fmt.Errorf("%w: archiver UID %d in %s", ErrCycleDetected, uid, field)
		}
		dc.visitingUIDs[uid] = true
		defer delete(dc.visitingUIDs, uid)
		targetRef, err := a.objectRefForUID(dc.state, uid)
		if err != nil {
			return "", false, err
		}
		return dc.resolveOptionalString(ctx, targetRef, field, depth+1)

	case 0xd:
		// NSMutableString archived wrapper: {"NS.string": <string or UID>, "$class": ...}
		dictRefs, err := a.doc.readDictRefs(ctx, dc.state, ref, depth)
		if err != nil {
			return "", false, err
		}
		strRef, ok := dictRefs["NS.string"]
		if !ok {
			return "", false, fmt.Errorf("%w: %s dictionary missing NS.string", ErrInvalidMBFile, field)
		}
		dc.state.visiting[ref] = true
		defer delete(dc.state.visiting, ref)
		s, present, err := dc.resolveOptionalString(ctx, strRef, field+".NS.string", depth+1)
		if err != nil {
			return "", false, err
		}
		if !present {
			return "", false, fmt.Errorf("%w: %s NS.string resolved to null", ErrInvalidMBFile, field)
		}
		return s, true, nil

	default:
		return "", false, fmt.Errorf("%w: %s must be string, CF$UID, or NS.string dict (marker 0x%02x)", ErrInvalidMBFile, field, marker)
	}
}
