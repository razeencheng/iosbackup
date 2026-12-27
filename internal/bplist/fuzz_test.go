package bplist

import (
	"context"
	"testing"
)

func FuzzOpenAndDecodeRoot(f *testing.F) {
	b := &rawBplistBuilder{refSize: 1}
	top := b.add(nil)
	b.objects[top] = b.encDict(
		[2]int{b.add(encASCII("IsEncrypted")), b.add(encTrue())},
		[2]int{b.add(encASCII("Device Name")), b.add(encUTF16BE("测试 🚀"))},
		[2]int{b.add(encASCII("Date")), b.add(encDate(813808984.0))},
		[2]int{b.add(encASCII("UID")), b.add(encUID(2, 300))},
	)
	f.Add(b.build(top))
	f.Add([]byte("bplist00"))
	f.Add(make([]byte, 40))

	lim := Limits{
		MaxObjects:      256,
		MaxDepth:        16,
		MaxVisitedNodes: 512,
		MaxRefEdges:     1024,
		MaxBlobBytes:    64 << 10,
		MaxStringBytes:  64 << 10,
		MaxAllocBytes:   128 << 10,
	}

	f.Fuzz(func(t *testing.T, data []byte) {
		doc, err := OpenBytes(data, lim)
		if err != nil {
			return
		}
		_, _ = doc.DecodeRoot(context.Background())
		_, _ = doc.DecodeRootDict(context.Background(), map[string]struct{}{"Applications": {}})
	})
}

func FuzzDecodeMBFile(f *testing.F) {
	b := &rawBplistBuilder{refSize: 1}
	top := b.add(nil)
	o0 := b.add(encASCII("$null"))
	o1 := b.add(b.encDict(
		[2]int{b.add(encASCII("Size")), b.add(encInt8(42))},
		[2]int{b.add(encASCII("ProtectionClass")), b.add(encInt8(3))},
		[2]int{b.add(encASCII("RelativePath")), b.add(encUID(1, 2))},
		[2]int{b.add(encASCII("EncryptionKey")), b.add(encUID(1, 3))},
	))
	o2 := b.add(encASCII("Library/test.db"))
	o3 := b.add(b.encDict([2]int{b.add(encASCII("NS.data")), b.add(encData(make([]byte, 44)))}))
	arr := b.add(b.encArray(o0, o1, o2, o3))
	topDict := b.add(b.encDict([2]int{b.add(encASCII("root")), b.add(encUID(1, 1))}))
	b.objects[top] = b.encDict(
		[2]int{b.add(encASCII("$archiver")), b.add(encASCII("NSKeyedArchiver"))},
		[2]int{b.add(encASCII("$version")), b.add(encInt32(100000))},
		[2]int{b.add(encASCII("$top")), topDict},
		[2]int{b.add(encASCII("$objects")), arr},
	)
	f.Add(b.build(top))
	f.Add([]byte("bplist00invalid"))

	lim := Limits{
		MaxObjects:      256,
		MaxDepth:        16,
		MaxVisitedNodes: 512,
		MaxRefEdges:     1024,
		MaxBlobBytes:    64 << 10,
		MaxStringBytes:  64 << 10,
		MaxAllocBytes:   128 << 10,
	}

	f.Fuzz(func(t *testing.T, data []byte) {
		_, _ = DecodeMBFile(context.Background(), data, lim)
	})
}
