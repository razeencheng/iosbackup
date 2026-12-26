package bplist

import (
	"bytes"
	"context"
	"errors"
	"testing"
)

// buildSyntheticArchiver builds an NSKeyedArchiver bplist00 with an explicit $objects slice
// and explicit $top.root UID (allowing non-1 root UIDs, cycles, and out-of-range UIDs).
func buildSyntheticArchiver(objects [][]byte, rootUID uint64, extraRootPairs ...func(*rawBplistBuilder) [2]int) []byte {
	b := &rawBplistBuilder{refSize: 2}
	topIdx := b.add(nil)

	objRefs := make([]int, len(objects))
	for i, obj := range objects {
		objRefs[i] = b.add(obj)
	}
	objectsArrayIdx := b.add(b.encArray(objRefs...))

	topDict := b.add(b.encDict([2]int{
		b.add(encASCII("root")),
		b.add(encUID(1, rootUID)),
	}))

	pairs := [][2]int{
		{b.add(encASCII("$archiver")), b.add(encASCII("NSKeyedArchiver"))},
		{b.add(encASCII("$version")), b.add(encInt32(100000))},
		{b.add(encASCII("$top")), topDict},
		{b.add(encASCII("$objects")), objectsArrayIdx},
	}
	for _, fn := range extraRootPairs {
		pairs = append(pairs, fn(b))
	}
	b.objects[topIdx] = b.encDict(pairs...)
	return b.build(topIdx)
}

func TestDecodeMBFileNonOneRootAndWrappedFieldsAndLazySkip(t *testing.T) {
	// Place MBFile at $objects[3] (NOT $objects[1]!), put a giant ExtendedAttributes blob at $objects[1],
	// wrap EncryptionKey & Digest in {"NS.data": ...}, wrap RelativePath & Target in {"NS.string": ...},
	// and verify Size=0 presence + BSDFlags isolation + lazy skipping of ExtendedAttributes.
	encKeyBytes := bytes.Repeat([]byte{0x44}, 44)
	digestBytes := bytes.Repeat([]byte{0xD1}, 20)

	b := &rawBplistBuilder{refSize: 2}
	topIdx := b.add(nil)

	// Build $objects elements inside b directly so dicts inside $objects can reference bplist keys/values cleanly.
	o0Null := b.add(encASCII("$null"))
	o1GiantXattr := b.add(encData(bytes.Repeat([]byte{0xEE}, 512<<10))) // 512 KiB > budget below -> MUST NOT be read!
	o2EncKeyWrapper := b.add(b.encDict(
		[2]int{b.add(encASCII("NS.data")), b.add(encData(encKeyBytes))},
	))
	o4DigestRaw := b.add(encData(digestBytes))
	o5DigestWrapper := b.add(b.encDict(
		[2]int{b.add(encASCII("NS.data")), b.add(encUID(1, 4))}, // indirection via UID 4!
	))
	o6PathWrapper := b.add(b.encDict(
		[2]int{b.add(encASCII("NS.string")), b.add(encUTF16BE("Library/Preferences/测试.plist"))},
	))
	o7TargetStr := b.add(encASCII("../target/link"))
	o8TargetWrapper := b.add(b.encDict(
		[2]int{b.add(encASCII("NS.string")), b.add(encUID(1, 7))},
	))
	o9Class := b.add(b.encDict(
		[2]int{b.add(encASCII("$classname")), b.add(encASCII("MBFile"))},
	))

	// $objects[3]: root MBFile dict (NOT index 1!)
	o3RootMBFile := b.add(b.encDict(
		[2]int{b.add(encASCII("$class")), b.add(encUID(1, 9))},
		[2]int{b.add(encASCII("Size")), b.add(encInt8(0))}, // explicit 0 (must be non-nil *int64 == 0)
		[2]int{b.add(encASCII("Mode")), b.add(encInt32(0o100644))},
		[2]int{b.add(encASCII("Birth")), b.add(encInt64(1700000001))},
		[2]int{b.add(encASCII("LastModified")), b.add(encInt64(1700000002))},
		[2]int{b.add(encASCII("LastStatusChange")), b.add(encInt64(1700000003))},
		[2]int{b.add(encASCII("UserID")), b.add(encInt16(501))},
		[2]int{b.add(encASCII("GroupID")), b.add(encInt16(501))},
		[2]int{b.add(encASCII("InodeNumber")), b.add(encInt128(0, 1<<63+7))},
		[2]int{b.add(encASCII("ProtectionClass")), b.add(encInt8(3))},
		[2]int{b.add(encASCII("Flags")), b.add(encInt32(0x20))}, // BSD UF_IMMUTABLE / st_flags -> BSDFlags!
		[2]int{b.add(encASCII("RelativePath")), b.add(encUID(1, 6))},
		[2]int{b.add(encASCII("Target")), b.add(encUID(1, 8))},
		[2]int{b.add(encASCII("EncryptionKey")), b.add(encUID(1, 2))},
		[2]int{b.add(encASCII("Digest")), b.add(encUID(1, 5))},
		[2]int{b.add(encASCII("ExtendedAttributes")), b.add(encUID(1, 1))},
	))

	objectsArr := b.add(b.encArray(
		o0Null, o1GiantXattr, o2EncKeyWrapper, o3RootMBFile,
		o4DigestRaw, o5DigestWrapper, o6PathWrapper, o7TargetStr, o8TargetWrapper, o9Class,
	))
	topDict := b.add(b.encDict([2]int{
		b.add(encASCII("root")),
		b.add(encUID(1, 3)), // root is $objects[3]
	}))
	b.objects[topIdx] = b.encDict(
		[2]int{b.add(encASCII("$archiver")), b.add(encASCII("NSKeyedArchiver"))},
		[2]int{b.add(encASCII("$version")), b.add(encInt32(100000))},
		[2]int{b.add(encASCII("$top")), topDict},
		[2]int{b.add(encASCII("$objects")), objectsArr},
	)
	raw := b.build(topIdx)

	counter := &byteCountReaderAt{r: bytes.NewReader(raw)}
	// Budget is 32 KiB << 512 KiB ExtendedAttributes; succeeds ONLY if lazy decoding skips ExtendedAttributes!
	lim := DefaultMBFileLimits()
	lim.MaxBlobBytes = 32 << 10
	lim.MaxAllocBytes = 32 << 10

	meta, err := DecodeMBFileReaderAt(context.Background(), counter, int64(len(raw)), lim)
	if err != nil {
		t.Fatalf("DecodeMBFileReaderAt failed: %v", err)
	}
	if meta.Size == nil || *meta.Size != 0 {
		t.Fatalf("Size=%v, want non-nil 0", meta.Size)
	}
	if meta.Mode == nil || *meta.Mode != 0o100644 {
		t.Fatalf("Mode=%v", meta.Mode)
	}
	if meta.ProtectionClass == nil || *meta.ProtectionClass != 3 {
		t.Fatalf("ProtectionClass=%v", meta.ProtectionClass)
	}
	if meta.BSDFlags == nil || *meta.BSDFlags != 0x20 {
		t.Fatalf("BSDFlags=%v, want 0x20", meta.BSDFlags)
	}
	if meta.InodeNumber == nil || *meta.InodeNumber != (1<<63+7) {
		t.Fatalf("InodeNumber=%v", meta.InodeNumber)
	}
	if !meta.HasRelativePath || meta.RelativePath != "Library/Preferences/测试.plist" {
		t.Fatalf("RelativePath=(%v,%q)", meta.HasRelativePath, meta.RelativePath)
	}
	if !meta.HasTarget || meta.Target != "../target/link" {
		t.Fatalf("Target=(%v,%q)", meta.HasTarget, meta.Target)
	}
	if !meta.HasEncryptionKey || !bytes.Equal(meta.EncryptionKey, encKeyBytes) {
		t.Fatalf("EncryptionKey=(%v,len=%d)", meta.HasEncryptionKey, len(meta.EncryptionKey))
	}
	if !meta.HasDigest || !bytes.Equal(meta.Digest, digestBytes) {
		t.Fatalf("Digest=(%v,len=%d)", meta.HasDigest, len(meta.Digest))
	}
	if totalRead := counter.reads.Load(); totalRead > 8192 {
		t.Fatalf("lazy MBFile read too many bytes (%d); likely read ExtendedAttributes", totalRead)
	}
}

func TestDecodeMBFilePresenceVsEmptyVsTypeError(t *testing.T) {
	t.Run("absent and $null fields vs explicit empty data", func(t *testing.T) {
		b := &rawBplistBuilder{refSize: 1}
		top := b.add(nil)
		o0 := b.add(encASCII("$null"))
		o2EmptyData := b.add(encData(nil))
		o1 := b.add(b.encDict(
			// Size omitted -> Size == nil
			// EncryptionKey points to $null -> HasEncryptionKey == false
			[2]int{b.add(encASCII("EncryptionKey")), b.add(encUID(1, 0))},
			// Digest points to empty 0-byte data -> HasDigest == true, len == 0
			[2]int{b.add(encASCII("Digest")), b.add(encUID(1, 2))},
		))
		arr := b.add(b.encArray(o0, o1, o2EmptyData))
		topDict := b.add(b.encDict([2]int{b.add(encASCII("root")), b.add(encUID(1, 1))}))
		b.objects[top] = b.encDict(
			[2]int{b.add(encASCII("$archiver")), b.add(encASCII("NSKeyedArchiver"))},
			[2]int{b.add(encASCII("$version")), b.add(encInt32(100000))},
			[2]int{b.add(encASCII("$top")), topDict},
			[2]int{b.add(encASCII("$objects")), arr},
		)

		meta, err := DecodeMBFile(context.Background(), b.build(top), DefaultMBFileLimits())
		if err != nil {
			t.Fatalf("DecodeMBFile failed: %v", err)
		}
		if meta.Size != nil {
			t.Fatalf("absent Size got %d, want nil", *meta.Size)
		}
		if meta.HasEncryptionKey || meta.EncryptionKey != nil {
			t.Fatalf("$null EncryptionKey got (%v,%v), want (false,nil)", meta.HasEncryptionKey, meta.EncryptionKey)
		}
		if !meta.HasDigest || meta.Digest == nil || len(meta.Digest) != 0 {
			t.Fatalf("empty Digest got (%v,%#v), want (true,[]byte{})", meta.HasDigest, meta.Digest)
		}
	})

	t.Run("type errors on EncryptionKey, Digest, Size, RelativePath", func(t *testing.T) {
		typeCases := []struct {
			name string
			key  string
			val  []byte
		}{
			{"EncryptionKey-is-string", "EncryptionKey", encASCII("not-bytes")},
			{"Digest-is-int", "Digest", encInt8(5)},
			{"Size-is-string", "Size", encASCII("123")},
			{"Size-is-negative", "Size", encInt64(-1)},
			{"RelativePath-is-int", "RelativePath", encInt8(1)},
			{"Target-is-data", "Target", encData([]byte{1, 2})},
		}
		for _, tc := range typeCases {
			t.Run(tc.name, func(t *testing.T) {
				b := &rawBplistBuilder{refSize: 1}
				top := b.add(nil)
				o0 := b.add(encASCII("$null"))
				o1 := b.add(b.encDict([2]int{b.add(encASCII(tc.key)), b.add(tc.val)}))
				arr := b.add(b.encArray(o0, o1))
				topDict := b.add(b.encDict([2]int{b.add(encASCII("root")), b.add(encUID(1, 1))}))
				b.objects[top] = b.encDict(
					[2]int{b.add(encASCII("$archiver")), b.add(encASCII("NSKeyedArchiver"))},
					[2]int{b.add(encASCII("$version")), b.add(encInt32(100000))},
					[2]int{b.add(encASCII("$top")), topDict},
					[2]int{b.add(encASCII("$objects")), arr},
				)
				if _, err := DecodeMBFile(context.Background(), b.build(top), DefaultMBFileLimits()); !errors.Is(err, ErrInvalidMBFile) {
					t.Fatalf("%s: err=%v, want ErrInvalidMBFile", tc.name, err)
				}
			})
		}
	})
}

func TestArchiverRejectsInvalidEnvelopeOutOfRangeUIDAndUIDCycles(t *testing.T) {
	t.Run("wrong $archiver", func(t *testing.T) {
		b := &rawBplistBuilder{}
		top := b.add(nil)
		o0 := b.add(encASCII("$null"))
		arr := b.add(b.encArray(o0))
		topDict := b.add(b.encDict([2]int{b.add(encASCII("root")), b.add(encUID(1, 0))}))
		b.objects[top] = b.encDict(
			[2]int{b.add(encASCII("$archiver")), b.add(encASCII("OtherArchiver"))},
			[2]int{b.add(encASCII("$version")), b.add(encInt32(100000))},
			[2]int{b.add(encASCII("$top")), topDict},
			[2]int{b.add(encASCII("$objects")), arr},
		)
		if _, err := DecodeMBFile(context.Background(), b.build(top), DefaultMBFileLimits()); !errors.Is(err, ErrInvalidArchiver) {
			t.Fatalf("err=%v, want ErrInvalidArchiver", err)
		}
	})

	t.Run("wrong $version", func(t *testing.T) {
		b := &rawBplistBuilder{}
		top := b.add(nil)
		o0 := b.add(encASCII("$null"))
		arr := b.add(b.encArray(o0))
		topDict := b.add(b.encDict([2]int{b.add(encASCII("root")), b.add(encUID(1, 0))}))
		b.objects[top] = b.encDict(
			[2]int{b.add(encASCII("$archiver")), b.add(encASCII("NSKeyedArchiver"))},
			[2]int{b.add(encASCII("$version")), b.add(encInt32(99999))},
			[2]int{b.add(encASCII("$top")), topDict},
			[2]int{b.add(encASCII("$objects")), arr},
		)
		if _, err := DecodeMBFile(context.Background(), b.build(top), DefaultMBFileLimits()); !errors.Is(err, ErrInvalidArchiver) {
			t.Fatalf("err=%v, want ErrInvalidArchiver", err)
		}
	})

	t.Run("$top.root UID out of range", func(t *testing.T) {
		raw := buildSyntheticArchiver([][]byte{encASCII("$null")}, 5)
		if _, err := DecodeMBFile(context.Background(), raw, DefaultMBFileLimits()); !errors.Is(err, ErrUIDOutOfRange) {
			t.Fatalf("err=%v, want ErrUIDOutOfRange", err)
		}
	})

	t.Run("UID cycle in $objects EncryptionKey", func(t *testing.T) {
		b := &rawBplistBuilder{refSize: 1}
		top := b.add(nil)
		o0 := b.add(encASCII("$null"))
		// $objects[1] (root) -> EncryptionKey = UID(2)
		// $objects[2] = {"NS.data": UID(3)}
		// $objects[3] = {"NS.data": UID(2)} -> cycle!
		o1 := b.add(b.encDict([2]int{b.add(encASCII("EncryptionKey")), b.add(encUID(1, 2))}))
		o2 := b.add(b.encDict([2]int{b.add(encASCII("NS.data")), b.add(encUID(1, 3))}))
		o3 := b.add(b.encDict([2]int{b.add(encASCII("NS.data")), b.add(encUID(1, 2))}))
		arr := b.add(b.encArray(o0, o1, o2, o3))
		topDict := b.add(b.encDict([2]int{b.add(encASCII("root")), b.add(encUID(1, 1))}))
		b.objects[top] = b.encDict(
			[2]int{b.add(encASCII("$archiver")), b.add(encASCII("NSKeyedArchiver"))},
			[2]int{b.add(encASCII("$version")), b.add(encInt32(100000))},
			[2]int{b.add(encASCII("$top")), topDict},
			[2]int{b.add(encASCII("$objects")), arr},
		)
		if _, err := DecodeMBFile(context.Background(), b.build(top), DefaultMBFileLimits()); !errors.Is(err, ErrCycleDetected) {
			t.Fatalf("UID cycle err=%v, want ErrCycleDetected", err)
		}
	})

	t.Run("field UID out of range despite bplist object index being in range", func(t *testing.T) {
		// Verifies strict separation of bplist objIndex space (many objects) vs $objects UID space (only 2 entries).
		b := &rawBplistBuilder{refSize: 1}
		top := b.add(nil)
		o0 := b.add(encASCII("$null"))
		// There are >10 bplist objects in this file, but $objects only has 2 elements (0, 1).
		// UID(3) is valid as a bplist object index, MUST fail as ErrUIDOutOfRange in $objects!
		o1 := b.add(b.encDict([2]int{b.add(encASCII("Digest")), b.add(encUID(1, 3))}))
		arr := b.add(b.encArray(o0, o1))
		topDict := b.add(b.encDict([2]int{b.add(encASCII("root")), b.add(encUID(1, 1))}))
		b.objects[top] = b.encDict(
			[2]int{b.add(encASCII("$archiver")), b.add(encASCII("NSKeyedArchiver"))},
			[2]int{b.add(encASCII("$version")), b.add(encInt32(100000))},
			[2]int{b.add(encASCII("$top")), topDict},
			[2]int{b.add(encASCII("$objects")), arr},
		)
		if _, err := DecodeMBFile(context.Background(), b.build(top), DefaultMBFileLimits()); !errors.Is(err, ErrUIDOutOfRange) {
			t.Fatalf("cross-space UID err=%v, want ErrUIDOutOfRange", err)
		}
	})

	t.Run("explicit $class validates MBFile and subclasses and rejects non-MBFile or $null", func(t *testing.T) {
		makeWithClass := func(classObj []byte, useNullClass bool) []byte {
			b := &rawBplistBuilder{refSize: 1}
			top := b.add(nil)
			o0 := b.add(encASCII("$null"))
			classUID := uint64(2)
			if useNullClass {
				classUID = 0
			}
			o1 := b.add(b.encDict(
				[2]int{b.add(encASCII("$class")), b.add(encUID(1, classUID))},
				[2]int{b.add(encASCII("Size")), b.add(encInt8(7))},
			))
			var arr int
			if useNullClass {
				arr = b.add(b.encArray(o0, o1))
			} else {
				o2 := b.add(classObj)
				arr = b.add(b.encArray(o0, o1, o2))
			}
			topDict := b.add(b.encDict([2]int{b.add(encASCII("root")), b.add(encUID(1, 1))}))
			b.objects[top] = b.encDict(
				[2]int{b.add(encASCII("$archiver")), b.add(encASCII("NSKeyedArchiver"))},
				[2]int{b.add(encASCII("$version")), b.add(encInt32(100000))},
				[2]int{b.add(encASCII("$top")), topDict},
				[2]int{b.add(encASCII("$objects")), arr},
			)
			return b.build(top)
		}

		// Subclass declaring MBFile in $classes must pass.
		bSub := &rawBplistBuilder{refSize: 1}
		topSub := bSub.add(nil)
		o0 := bSub.add(encASCII("$null"))
		o1 := bSub.add(bSub.encDict(
			[2]int{bSub.add(encASCII("$class")), bSub.add(encUID(1, 2))},
			[2]int{bSub.add(encASCII("Size")), bSub.add(encInt8(7))},
		))
		o2 := bSub.add(bSub.encDict(
			[2]int{bSub.add(encASCII("$classname")), bSub.add(encASCII("CustomMBFile"))},
			[2]int{bSub.add(encASCII("$classes")), bSub.add(bSub.encArray(bSub.add(encASCII("CustomMBFile")), bSub.add(encASCII("MBFile")), bSub.add(encASCII("NSObject"))))},
		))
		arrSub := bSub.add(bSub.encArray(o0, o1, o2))
		topDictSub := bSub.add(bSub.encDict([2]int{bSub.add(encASCII("root")), bSub.add(encUID(1, 1))}))
		bSub.objects[topSub] = bSub.encDict(
			[2]int{bSub.add(encASCII("$archiver")), bSub.add(encASCII("NSKeyedArchiver"))},
			[2]int{bSub.add(encASCII("$version")), bSub.add(encInt32(100000))},
			[2]int{bSub.add(encASCII("$top")), topDictSub},
			[2]int{bSub.add(encASCII("$objects")), arrSub},
		)
		if meta, err := DecodeMBFile(context.Background(), bSub.build(topSub), DefaultMBFileLimits()); err != nil || meta.Size == nil || *meta.Size != 7 {
			t.Fatalf("MBFile subclass rejected: meta=%+v err=%v", meta, err)
		}

		// $class pointing to NSDictionary must be rejected.
		bBad := &rawBplistBuilder{refSize: 1}
		topBad := bBad.add(nil)
		bo0 := bBad.add(encASCII("$null"))
		bo1 := bBad.add(bBad.encDict([2]int{bBad.add(encASCII("$class")), bBad.add(encUID(1, 2))}))
		bo2 := bBad.add(bBad.encDict(
			[2]int{bBad.add(encASCII("$classname")), bBad.add(encASCII("NSDictionary"))},
			[2]int{bBad.add(encASCII("$classes")), bBad.add(bBad.encArray(bBad.add(encASCII("NSDictionary")), bBad.add(encASCII("NSObject"))))},
		))
		arrBad := bBad.add(bBad.encArray(bo0, bo1, bo2))
		topDictBad := bBad.add(bBad.encDict([2]int{bBad.add(encASCII("root")), bBad.add(encUID(1, 1))}))
		bBad.objects[topBad] = bBad.encDict(
			[2]int{bBad.add(encASCII("$archiver")), bBad.add(encASCII("NSKeyedArchiver"))},
			[2]int{bBad.add(encASCII("$version")), bBad.add(encInt32(100000))},
			[2]int{bBad.add(encASCII("$top")), topDictBad},
			[2]int{bBad.add(encASCII("$objects")), arrBad},
		)
		if _, err := DecodeMBFile(context.Background(), bBad.build(topBad), DefaultMBFileLimits()); !errors.Is(err, ErrInvalidMBFile) {
			t.Fatalf("NSDictionary $class err=%v, want ErrInvalidMBFile", err)
		}

		// $class pointing to $null must be rejected.
		if _, err := DecodeMBFile(context.Background(), makeWithClass(nil, true), DefaultMBFileLimits()); !errors.Is(err, ErrInvalidMBFile) {
			t.Fatalf("$null $class err=%v, want ErrInvalidMBFile", err)
		}
	})

	t.Run("preserves ErrLimitExceeded and context.Canceled error chains", func(t *testing.T) {
		b := &rawBplistBuilder{refSize: 1}
		top := b.add(nil)
		o0 := b.add(encASCII("$null"))
		o1 := b.add(b.encDict([2]int{b.add(encASCII("Size")), b.add(encInt8(1))}))
		arr := b.add(b.encArray(o0, o1))
		topDict := b.add(b.encDict([2]int{b.add(encASCII("root")), b.add(encUID(1, 1))}))
		b.objects[top] = b.encDict(
			[2]int{b.add(encASCII("$archiver")), b.add(encASCII("NSKeyedArchiver"))},
			[2]int{b.add(encASCII("$version")), b.add(encInt32(100000))},
			[2]int{b.add(encASCII("$top")), topDict},
			[2]int{b.add(encASCII("$objects")), arr},
		)
		raw := b.build(top)

		// Tight MaxVisitedNodes must surface ErrLimitExceeded (NOT ErrInvalidMBFile/ErrInvalidArchiver).
		lim := DefaultMBFileLimits()
		lim.MaxVisitedNodes = 8
		_, err := DecodeMBFile(context.Background(), raw, lim)
		if !errors.Is(err, ErrLimitExceeded) || errors.Is(err, ErrInvalidMBFile) || errors.Is(err, ErrInvalidArchiver) {
			t.Fatalf("limit error was masked: %v", err)
		}
	})

	t.Run("$objects entry cycling back to outer archive root rejected as ErrCycleDetected", func(t *testing.T) {
		b := &rawBplistBuilder{refSize: 1}
		top := b.add(nil)
		o0 := b.add(encASCII("$null"))
		// $objects[1] points directly back to the outer archive dictionary (top)!
		arr := b.add(b.encArray(o0, top))
		topDict := b.add(b.encDict([2]int{b.add(encASCII("root")), b.add(encUID(1, 1))}))
		b.objects[top] = b.encDict(
			[2]int{b.add(encASCII("$archiver")), b.add(encASCII("NSKeyedArchiver"))},
			[2]int{b.add(encASCII("$version")), b.add(encInt32(100000))},
			[2]int{b.add(encASCII("$top")), topDict},
			[2]int{b.add(encASCII("$objects")), arr},
		)
		if _, err := DecodeMBFile(context.Background(), b.build(top), DefaultMBFileLimits()); !errors.Is(err, ErrCycleDetected) {
			t.Fatalf("archive root cycle err=%v, want ErrCycleDetected", err)
		}
	})

	t.Run("DecodeMBFileReaderAt checks context before calling ReadAt", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		diskErr := errors.New("should not be read")
		if _, err := DecodeMBFileReaderAt(ctx, failingReaderAt{err: diskErr}, 64, DefaultMBFileLimits()); !errors.Is(err, context.Canceled) {
			t.Fatalf("pre-cancelled DecodeMBFileReaderAt err=%v, want context.Canceled", err)
		}
	})

	t.Run("$top cycling back to archive root rejected as ErrCycleDetected", func(t *testing.T) {
		b := &rawBplistBuilder{refSize: 1}
		top := b.add(nil)
		o0 := b.add(encASCII("$null"))
		o1 := b.add(b.encDict([2]int{b.add(encASCII("Size")), b.add(encInt8(1))}))
		arr := b.add(b.encArray(o0, o1))
		// $top points directly to top (archive root), which also contains "root" = UID(1)!
		b.objects[top] = b.encDict(
			[2]int{b.add(encASCII("$archiver")), b.add(encASCII("NSKeyedArchiver"))},
			[2]int{b.add(encASCII("$version")), b.add(encInt32(100000))},
			[2]int{b.add(encASCII("$top")), top},
			[2]int{b.add(encASCII("root")), b.add(encUID(1, 1))},
			[2]int{b.add(encASCII("$objects")), arr},
		)
		if _, err := DecodeMBFile(context.Background(), b.build(top), DefaultMBFileLimits()); !errors.Is(err, ErrCycleDetected) {
			t.Fatalf("$top->root cycle err=%v, want ErrCycleDetected", err)
		}
	})

	t.Run("repeated DecodeMBFile on same Archiver isolates per-call budgets", func(t *testing.T) {
		b := &rawBplistBuilder{refSize: 1}
		top := b.add(nil)
		o0 := b.add(encASCII("$null"))
		o1 := b.add(b.encDict([2]int{b.add(encASCII("Digest")), b.add(encData(bytes.Repeat([]byte{0xab}, 20)))}))
		arr := b.add(b.encArray(o0, o1))
		topDict := b.add(b.encDict([2]int{b.add(encASCII("root")), b.add(encUID(1, 1))}))
		b.objects[top] = b.encDict(
			[2]int{b.add(encASCII("$archiver")), b.add(encASCII("NSKeyedArchiver"))},
			[2]int{b.add(encASCII("$version")), b.add(encInt32(100000))},
			[2]int{b.add(encASCII("$top")), topDict},
			[2]int{b.add(encASCII("$objects")), arr},
		)
		lim := DefaultMBFileLimits()
		lim.MaxBlobBytes = 20 // exact fit for 1 call; would fail on 2nd call if state leaked!
		doc, err := OpenBytes(b.build(top), lim)
		if err != nil {
			t.Fatal(err)
		}
		arch, err := OpenArchiver(context.Background(), doc)
		if err != nil {
			t.Fatal(err)
		}
		for i := 0; i < 3; i++ {
			meta, err := arch.DecodeMBFile(context.Background())
			if err != nil || !meta.HasDigest || len(meta.Digest) != 20 {
				t.Fatalf("call %d failed: meta=%+v err=%v", i, meta, err)
			}
		}
	})
}
