package bplist

import (
	"errors"
	"fmt"
)

var (
	// ErrInvalidPlist reports a structurally malformed bplist00 stream (header, trailer,
	// marker, object offset, length encoding, or non-string dictionary key).
	ErrInvalidPlist = errors.New("bplist: invalid binary plist")

	// ErrLimitExceeded is the base sentinel for all resource budget violations
	// (object count, depth, visited nodes, reference edges, BLOB/string/allocated bytes).
	ErrLimitExceeded = errors.New("bplist: parsing limit exceeded")

	// ErrDepthLimitExceeded reports container nesting beyond Limits.MaxDepth.
	ErrDepthLimitExceeded = fmt.Errorf("%w: nesting depth limit exceeded", ErrLimitExceeded)

	// ErrSizeLimitExceeded reports raw BLOB, decoded string, or cumulative allocation
	// bytes exceeding Limits.
	ErrSizeLimitExceeded = fmt.Errorf("%w: size budget exceeded", ErrLimitExceeded)

	// ErrCycleDetected reports a cycle in the bplist00 object graph or NSKeyedArchiver $objects UID graph.
	ErrCycleDetected = errors.New("bplist: cyclic object reference")

	// ErrDuplicateKey reports a duplicate key in a binary plist dictionary.
	ErrDuplicateKey = errors.New("bplist: duplicate dictionary key")

	// ErrIntegerOverflow reports a 128-bit integer (0x14), CF$UID (0x8x), or length value
	// that cannot be represented without overflow.
	ErrIntegerOverflow = errors.New("bplist: integer overflow")

	// ErrNonFiniteFloat reports a NaN, Inf, or out-of-range timestamp in a real or date object.
	ErrNonFiniteFloat = errors.New("bplist: non-finite floating-point value")

	// ErrInvalidArchiver reports a malformed NSKeyedArchiver top-level envelope
	// ($archiver, $version, $top.root, or $objects).
	ErrInvalidArchiver = errors.New("bplist: invalid NSKeyedArchiver archive")

	// ErrUIDOutOfRange reports an NSKeyedArchiver CF$UID outside the bounds of $objects.
	ErrUIDOutOfRange = errors.New("bplist: NSKeyedArchiver UID out of range")

	// ErrInvalidMBFile reports an MBFile field with an unexpected type or invalid value.
	ErrInvalidMBFile = errors.New("bplist: invalid MBFile metadata")
)
