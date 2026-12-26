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
	state          *decodeState
	archiveRootRef objIndex
	objectsArrRef  objIndex
	rootUID        UID
	objectsBase    uint64
	objectsCount   uint64
	zeroIsNull     bool
	visitingUIDs   map[UID]bool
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
	objectsBase, objectsCount, err := doc.readArrayBounds(ctx, state, objectsRef, 2)
	if err != nil {
		return nil, wrapArchiveFormatErr(ErrInvalidArchiver, "invalid $objects", err)
	}
	if objectsCount == 0 {
		return nil, fmt.Errorf("%w: empty $objects array", ErrInvalidArchiver)
	}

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
		state:          state,
		archiveRootRef: doc.topObject,
		objectsArrRef:  objectsRef,
		rootUID:        rootUID,
		objectsBase:    objectsBase,
		objectsCount:   objectsCount,
		visitingUIDs:   make(map[UID]bool, 8),
	}

	// Keep outer archive root and $objects array marked as active ancestors so any entry
	// inside $objects referencing back to them is rejected with ErrCycleDetected.
	state.visiting[doc.topObject] = true
	state.visiting[objectsRef] = true
	defer func() {
		delete(state.visiting, doc.topObject)
		delete(state.visiting, objectsRef)
	}()

	// Check lazily whether $objects[0] is the standard 5-character "$null" placeholder
	// without materializing large non-null objects at index 0.
	zeroObjRef, err := a.objectRefForUID(0)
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
	return a, nil
}

// RootUID returns the CF$UID declared in $top.root.
func (a *Archiver) RootUID() UID { return a.rootUID }

// ObjectsCount returns the number of entries in $objects.
func (a *Archiver) ObjectsCount() uint64 { return a.objectsCount }

// objectRefForUID translates an NSKeyedArchiver UID into its underlying bplist00 objIndex.
func (a *Archiver) objectRefForUID(uid UID) (objIndex, error) {
	if uint64(uid) >= a.objectsCount {
		return 0, fmt.Errorf("%w: UID %d >= %d", ErrUIDOutOfRange, uid, a.objectsCount)
	}
	if err := a.state.chargeEdges(1); err != nil {
		return 0, err
	}
	pos := a.objectsBase + uint64(uid)*uint64(a.doc.objectRefSize)
	return a.doc.readRefAt(pos)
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
	if lim == (Limits{}) {
		lim = DefaultMBFileLimits()
	}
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

// DecodeMBFile lazily extracts MBFileMeta starting from $top.root.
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
	if a.visitingUIDs[a.rootUID] {
		return MBFileMeta{}, fmt.Errorf("%w: archiver UID %d", ErrCycleDetected, a.rootUID)
	}
	a.visitingUIDs[a.rootUID] = true
	defer delete(a.visitingUIDs, a.rootUID)

	// Retain outer archive root and $objects array in bplist active-ancestor tracking
	// so $objects entries pointing back to the envelope fail with ErrCycleDetected.
	a.state.visiting[a.archiveRootRef] = true
	a.state.visiting[a.objectsArrRef] = true
	defer func() {
		delete(a.state.visiting, a.archiveRootRef)
		delete(a.state.visiting, a.objectsArrRef)
	}()

	rootObjRef, err := a.objectRefForUID(a.rootUID)
	if err != nil {
		return MBFileMeta{}, err
	}
	fields, err := a.doc.readDictRefs(ctx, a.state, rootObjRef, 3)
	if err != nil {
		return MBFileMeta{}, wrapArchiveFormatErr(ErrInvalidMBFile, "root MBFile is not a dictionary", err)
	}
	a.state.visiting[rootObjRef] = true
	defer delete(a.state.visiting, rootObjRef)

	// When $class is declared on the root object, validate that it resolves to a class
	// descriptor whose $classname or $classes inheritance chain includes MBFile.
	// Minimal fixtures without $class remain accepted.
	if classRef, ok := fields["$class"]; ok {
		if err := a.validateMBFileClass(ctx, classRef, 4); err != nil {
			return MBFileMeta{}, err
		}
	}

	var meta MBFileMeta

	if ref, ok := fields["Size"]; ok {
		v, present, err := a.resolveOptionalNonNegInt64(ctx, ref, "Size", 4)
		if err != nil {
			return MBFileMeta{}, err
		}
		if present {
			meta.Size = &v
		}
	}
	if ref, ok := fields["Mode"]; ok {
		v, present, err := a.resolveOptionalInt64(ctx, ref, "Mode", 4)
		if err != nil {
			return MBFileMeta{}, err
		}
		if present {
			meta.Mode = &v
		}
	}
	if ref, ok := fields["Birth"]; ok {
		v, present, err := a.resolveOptionalInt64(ctx, ref, "Birth", 4)
		if err != nil {
			return MBFileMeta{}, err
		}
		if present {
			meta.Birth = &v
		}
	}
	if ref, ok := fields["LastModified"]; ok {
		v, present, err := a.resolveOptionalInt64(ctx, ref, "LastModified", 4)
		if err != nil {
			return MBFileMeta{}, err
		}
		if present {
			meta.LastModified = &v
		}
	}
	if ref, ok := fields["LastStatusChange"]; ok {
		v, present, err := a.resolveOptionalInt64(ctx, ref, "LastStatusChange", 4)
		if err != nil {
			return MBFileMeta{}, err
		}
		if present {
			meta.LastStatusChange = &v
		}
	}
	if ref, ok := fields["UserID"]; ok {
		v, present, err := a.resolveOptionalUint32(ctx, ref, "UserID", 4)
		if err != nil {
			return MBFileMeta{}, err
		}
		if present {
			meta.UserID = &v
		}
	}
	if ref, ok := fields["GroupID"]; ok {
		v, present, err := a.resolveOptionalUint32(ctx, ref, "GroupID", 4)
		if err != nil {
			return MBFileMeta{}, err
		}
		if present {
			meta.GroupID = &v
		}
	}
	if ref, ok := fields["InodeNumber"]; ok {
		v, present, err := a.resolveOptionalUint64(ctx, ref, "InodeNumber", 4)
		if err != nil {
			return MBFileMeta{}, err
		}
		if present {
			meta.InodeNumber = &v
		}
	}
	if ref, ok := fields["ProtectionClass"]; ok {
		v, present, err := a.resolveOptionalUint32(ctx, ref, "ProtectionClass", 4)
		if err != nil {
			return MBFileMeta{}, err
		}
		if present {
			meta.ProtectionClass = &v
		}
	}
	// MBFile "Flags" is BSD stat.st_flags, stored in BSDFlags to prevent confusion with SQLite Files.flags.
	if ref, ok := fields["Flags"]; ok {
		v, present, err := a.resolveOptionalUint32(ctx, ref, "Flags", 4)
		if err != nil {
			return MBFileMeta{}, err
		}
		if present {
			meta.BSDFlags = &v
		}
	}

	if ref, ok := fields["RelativePath"]; ok {
		s, present, err := a.resolveOptionalString(ctx, ref, "RelativePath", 4)
		if err != nil {
			return MBFileMeta{}, err
		}
		if present {
			meta.HasRelativePath = true
			meta.RelativePath = s
		}
	}
	if ref, ok := fields["Target"]; ok {
		s, present, err := a.resolveOptionalString(ctx, ref, "Target", 4)
		if err != nil {
			return MBFileMeta{}, err
		}
		if present {
			meta.HasTarget = true
			meta.Target = s
		}
	}
	if ref, ok := fields["EncryptionKey"]; ok {
		b, present, err := a.resolveOptionalData(ctx, ref, "EncryptionKey", 4)
		if err != nil {
			return MBFileMeta{}, err
		}
		if present {
			meta.HasEncryptionKey = true
			meta.EncryptionKey = b
		}
	}
	if ref, ok := fields["Digest"]; ok {
		b, present, err := a.resolveOptionalData(ctx, ref, "Digest", 4)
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

func (a *Archiver) validateMBFileClass(ctx context.Context, classRef objIndex, depth int) error {
	classVal, err := a.doc.decodeObject(ctx, a.state, classRef, depth)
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
	if a.visitingUIDs[uid] {
		return fmt.Errorf("%w: $class UID %d", ErrCycleDetected, uid)
	}
	a.visitingUIDs[uid] = true
	defer delete(a.visitingUIDs, uid)

	classObjRef, err := a.objectRefForUID(uid)
	if err != nil {
		return err
	}
	descRefs, err := a.doc.readDictRefs(ctx, a.state, classObjRef, depth+1)
	if err != nil {
		return wrapArchiveFormatErr(ErrInvalidMBFile, "$class descriptor is not a dictionary", err)
	}
	a.state.visiting[classObjRef] = true
	defer delete(a.state.visiting, classObjRef)

	nameRef, ok := descRefs["$classname"]
	if !ok {
		return fmt.Errorf("%w: $class descriptor missing $classname", ErrInvalidMBFile)
	}
	nameVal, err := a.doc.decodeObject(ctx, a.state, nameRef, depth+2)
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
		classesVal, err := a.doc.decodeObject(ctx, a.state, classesRef, depth+2)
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

func (a *Archiver) resolveOptionalInt64(ctx context.Context, ref objIndex, field string, depth int) (int64, bool, error) {
	if depth > a.doc.limits.MaxDepth {
		return 0, false, fmt.Errorf("%w: depth %d > %d", ErrDepthLimitExceeded, depth, a.doc.limits.MaxDepth)
	}
	val, err := a.doc.decodeObject(ctx, a.state, ref, depth)
	if err != nil {
		return 0, false, err
	}
	switch v := val.(type) {
	case nil:
		return 0, false, nil
	case int64:
		return v, true, nil
	case UID:
		if a.isNullUID(v) {
			return 0, false, nil
		}
		if a.visitingUIDs[v] {
			return 0, false, fmt.Errorf("%w: archiver UID %d in %s", ErrCycleDetected, v, field)
		}
		a.visitingUIDs[v] = true
		defer delete(a.visitingUIDs, v)
		targetRef, err := a.objectRefForUID(v)
		if err != nil {
			return 0, false, err
		}
		return a.resolveOptionalInt64(ctx, targetRef, field, depth+1)
	default:
		return 0, false, fmt.Errorf("%w: %s must be integer, got %T", ErrInvalidMBFile, field, val)
	}
}

func (a *Archiver) resolveOptionalNonNegInt64(ctx context.Context, ref objIndex, field string, depth int) (int64, bool, error) {
	v, ok, err := a.resolveOptionalInt64(ctx, ref, field, depth)
	if err != nil || !ok {
		return 0, ok, err
	}
	if v < 0 {
		return 0, false, fmt.Errorf("%w: %s must be non-negative, got %d", ErrInvalidMBFile, field, v)
	}
	return v, true, nil
}

func (a *Archiver) resolveOptionalUint32(ctx context.Context, ref objIndex, field string, depth int) (uint32, bool, error) {
	v, ok, err := a.resolveOptionalInt64(ctx, ref, field, depth)
	if err != nil || !ok {
		return 0, ok, err
	}
	if v < 0 || v > math.MaxUint32 {
		return 0, false, fmt.Errorf("%w: %s value %d out of uint32 range", ErrInvalidMBFile, field, v)
	}
	return uint32(v), true, nil
}

func (a *Archiver) resolveOptionalUint64(ctx context.Context, ref objIndex, field string, depth int) (uint64, bool, error) {
	if depth > a.doc.limits.MaxDepth {
		return 0, false, fmt.Errorf("%w: depth %d > %d", ErrDepthLimitExceeded, depth, a.doc.limits.MaxDepth)
	}
	val, err := a.doc.decodeObject(ctx, a.state, ref, depth)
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
		if a.visitingUIDs[v] {
			return 0, false, fmt.Errorf("%w: archiver UID %d in %s", ErrCycleDetected, v, field)
		}
		a.visitingUIDs[v] = true
		defer delete(a.visitingUIDs, v)
		targetRef, err := a.objectRefForUID(v)
		if err != nil {
			return 0, false, err
		}
		return a.resolveOptionalUint64(ctx, targetRef, field, depth+1)
	default:
		return 0, false, fmt.Errorf("%w: %s must be integer, got %T", ErrInvalidMBFile, field, val)
	}
}

// resolveOptionalData resolves an NSData / NSMutableData field (raw []byte, UID -> []byte,
// UID -> $null, or dict/UID -> {"NS.data": []byte | UID}). Used for both EncryptionKey and Digest.
func (a *Archiver) resolveOptionalData(ctx context.Context, ref objIndex, field string, depth int) ([]byte, bool, error) {
	if depth > a.doc.limits.MaxDepth {
		return nil, false, fmt.Errorf("%w: depth %d > %d", ErrDepthLimitExceeded, depth, a.doc.limits.MaxDepth)
	}
	if a.state.visiting[ref] {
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
		val, err := a.doc.decodeObject(ctx, a.state, ref, depth)
		if err != nil {
			return nil, false, err
		}
		b, ok := val.([]byte)
		if !ok {
			return nil, false, fmt.Errorf("%w: %s expected bytes, got %T", ErrInvalidMBFile, field, val)
		}
		return b, true, nil

	case 0x8:
		val, err := a.doc.decodeObject(ctx, a.state, ref, depth)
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
		if a.visitingUIDs[uid] {
			return nil, false, fmt.Errorf("%w: archiver UID %d in %s", ErrCycleDetected, uid, field)
		}
		a.visitingUIDs[uid] = true
		defer delete(a.visitingUIDs, uid)
		targetRef, err := a.objectRefForUID(uid)
		if err != nil {
			return nil, false, err
		}
		return a.resolveOptionalData(ctx, targetRef, field, depth+1)

	case 0xd:
		// NSMutableData / NSData archived wrapper: {"NS.data": <bytes or UID>, "$class": ...}
		dictRefs, err := a.doc.readDictRefs(ctx, a.state, ref, depth)
		if err != nil {
			return nil, false, err
		}
		dataRef, ok := dictRefs["NS.data"]
		if !ok {
			return nil, false, fmt.Errorf("%w: %s dictionary missing NS.data", ErrInvalidMBFile, field)
		}
		a.state.visiting[ref] = true
		defer delete(a.state.visiting, ref)
		b, present, err := a.resolveOptionalData(ctx, dataRef, field+".NS.data", depth+1)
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
func (a *Archiver) resolveOptionalString(ctx context.Context, ref objIndex, field string, depth int) (string, bool, error) {
	if depth > a.doc.limits.MaxDepth {
		return "", false, fmt.Errorf("%w: depth %d > %d", ErrDepthLimitExceeded, depth, a.doc.limits.MaxDepth)
	}
	if a.state.visiting[ref] {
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
		val, err := a.doc.decodeObject(ctx, a.state, ref, depth)
		if err != nil {
			return "", false, err
		}
		s, ok := val.(string)
		if !ok {
			return "", false, fmt.Errorf("%w: %s expected string, got %T", ErrInvalidMBFile, field, val)
		}
		return s, true, nil

	case 0x8:
		val, err := a.doc.decodeObject(ctx, a.state, ref, depth)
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
		if a.visitingUIDs[uid] {
			return "", false, fmt.Errorf("%w: archiver UID %d in %s", ErrCycleDetected, uid, field)
		}
		a.visitingUIDs[uid] = true
		defer delete(a.visitingUIDs, uid)
		targetRef, err := a.objectRefForUID(uid)
		if err != nil {
			return "", false, err
		}
		return a.resolveOptionalString(ctx, targetRef, field, depth+1)

	case 0xd:
		// NSMutableString archived wrapper: {"NS.string": <string or UID>, "$class": ...}
		dictRefs, err := a.doc.readDictRefs(ctx, a.state, ref, depth)
		if err != nil {
			return "", false, err
		}
		strRef, ok := dictRefs["NS.string"]
		if !ok {
			return "", false, fmt.Errorf("%w: %s dictionary missing NS.string", ErrInvalidMBFile, field)
		}
		a.state.visiting[ref] = true
		defer delete(a.state.visiting, ref)
		s, present, err := a.resolveOptionalString(ctx, strRef, field+".NS.string", depth+1)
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
