package ioscrypto

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/sha1"
	"encoding/binary"
	"errors"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"
)

func encryptPKCS7CBC(t testing.TB, key [32]byte, plain []byte) []byte {
	t.Helper()
	block, err := aes.NewCipher(key[:])
	if err != nil {
		t.Fatal(err)
	}
	pad := aes.BlockSize - (len(plain) % aes.BlockSize)
	padded := make([]byte, len(plain)+pad)
	copy(padded, plain)
	for i := len(plain); i < len(padded); i++ {
		padded[i] = byte(pad)
	}
	var zeroIV [aes.BlockSize]byte
	mode := cipher.NewCBCEncrypter(block, zeroIV[:])
	ct := make([]byte, len(padded))
	mode.CryptBlocks(ct, padded)
	return ct
}

func encryptRawCBC(t testing.TB, key [32]byte, plain []byte) []byte {
	t.Helper()
	if len(plain)%aes.BlockSize != 0 {
		t.Fatalf("raw CBC requires block-aligned input, got %d", len(plain))
	}
	block, err := aes.NewCipher(key[:])
	if err != nil {
		t.Fatal(err)
	}
	var zeroIV [aes.BlockSize]byte
	mode := cipher.NewCBCEncrypter(block, zeroIV[:])
	ct := make([]byte, len(plain))
	mode.CryptBlocks(ct, plain)
	return ct
}

type countingReaderAt struct {
	r         io.ReaderAt
	lastRead  atomic.Int64
	totalRead atomic.Int64
	maxChunk  int // optional forced short ReadAt chunk size
}

func (c *countingReaderAt) ReadAt(p []byte, off int64) (int, error) {
	buf := p
	if c.maxChunk > 0 && len(buf) > c.maxChunk {
		buf = buf[:c.maxChunk]
	}
	n, err := c.r.ReadAt(buf, off)
	c.lastRead.Add(int64(n))
	c.totalRead.Add(int64(n))
	return n, err
}

func TestCBCReaderAtRandomAccessAndAmplificationBound(t *testing.T) {
	var key [32]byte
	for i := range key {
		key[i] = byte(i + 1)
	}
	// 100 KiB deterministic plaintext spanning both small (<4 KiB) and multi-chunk (>32 KiB) paths.
	plain := make([]byte, 100*1024+7)
	for i := range plain {
		plain[i] = byte((i*31 + 17) & 0xff)
	}
	ct := encryptPKCS7CBC(t, key, plain)

	counter := &countingReaderAt{r: bytes.NewReader(ct)}
	cbc, err := NewCBCReaderAt(counter, int64(len(ct)), key)
	if err != nil {
		t.Fatalf("NewCBCReaderAt failed: %v", err)
	}
	if cbc.PlaintextSize() != int64(len(plain)) || cbc.CiphertextSize() != int64(len(ct)) {
		t.Fatalf("sizes plain=%d cipher=%d, want %d/%d", cbc.PlaintextSize(), cbc.CiphertextSize(), len(plain), len(ct))
	}
	if cbc.PaddingMode() != CBCPaddingPKCS7 || !cbc.HasValidatedPadding() {
		t.Fatalf("unexpected padding status: mode=%d valid=%v", cbc.PaddingMode(), cbc.HasValidatedPadding())
	}

	// Verify worst-case amplification: offset 31 (15 bytes into block 1), length 2 bytes ->
	// spans blocks 1 and 2 (32B) + block 0 IV (16B) = 48B = len(2) + 46B!
	counter.lastRead.Store(0)
	buf := make([]byte, 2)
	n, err := cbc.ReadAt(buf, 31)
	if err != nil || n != 2 || !bytes.Equal(buf, plain[31:33]) {
		t.Fatalf("worst-case read: n=%d err=%v got=%x want=%x", n, err, buf, plain[31:33])
	}
	if readBytes := counter.lastRead.Load(); readBytes != 48 {
		t.Fatalf("worst-case amplification read %d bytes, want exact 48 (len+46)", readBytes)
	}

	// Sweep offsets, lengths, cross-block, multi-chunk, and EOF boundaries.
	offsets := []int64{0, 1, 15, 16, 17, 31, 32, 4095, 4096, 4097, 32767, 32768, int64(len(plain)) - 17, int64(len(plain)) - 1}
	lengths := []int{0, 1, 2, 15, 16, 17, 64, 4096, 4097, 40000}
	for _, off := range offsets {
		for _, length := range lengths {
			counter.lastRead.Store(0)
			dst := make([]byte, length)
			n, err := cbc.ReadAt(dst, off)
			wantEnd := off + int64(length)
			wantEOF := false
			if wantEnd > int64(len(plain)) {
				wantEnd = int64(len(plain))
				wantEOF = true
			}
			wantN := int(wantEnd - off)
			if n != wantN {
				t.Fatalf("off=%d len=%d: n=%d, want %d (err=%v)", off, length, n, wantN, err)
			}
			if wantEOF && !errors.Is(err, io.EOF) {
				t.Fatalf("off=%d len=%d: err=%v, want io.EOF", off, length, err)
			}
			if !wantEOF && err != nil {
				t.Fatalf("off=%d len=%d: unexpected err=%v", off, length, err)
			}
			if !bytes.Equal(dst[:n], plain[off:wantEnd]) {
				t.Fatalf("off=%d len=%d: plaintext mismatch", off, length)
			}
			if n > 0 && counter.lastRead.Load() > int64(n)+46 {
				t.Fatalf("off=%d len=%d: read amplification %d > %d+46", off, length, counter.lastRead.Load(), n)
			}
		}
	}
}

func TestCBCReaderAtEdgeCasesAndContracts(t *testing.T) {
	var key [32]byte
	key[0] = 0x42
	plain := []byte("hello world from synthetic iosbackup test!")
	ct := encryptPKCS7CBC(t, key, plain)

	// Underlying ReaderAt returning short chunks (7 bytes per call).
	shortReader := &countingReaderAt{r: bytes.NewReader(ct), maxChunk: 7}
	cbc, err := NewCBCReaderAt(shortReader, int64(len(ct)), key)
	if err != nil {
		t.Fatalf("NewCBCReaderAt with short reader failed: %v", err)
	}
	got := make([]byte, len(plain))
	if n, err := cbc.ReadAt(got, 0); err != nil || n != len(plain) || !bytes.Equal(got, plain) {
		t.Fatalf("short reader ReadAt: n=%d err=%v got=%q", n, err, got)
	}

	// Negative offset must return ErrNegativeOffset.
	if n, err := cbc.ReadAt(got[:1], -1); !errors.Is(err, ErrNegativeOffset) || n != 0 {
		t.Fatalf("negative offset: n=%d err=%v", n, err)
	}

	// Exact EOF and past EOF (including near math.MaxInt64 addition overflow).
	for _, off := range []int64{int64(len(plain)), int64(len(plain)) + 100, math.MaxInt64 - 5, math.MaxInt64} {
		if n, err := cbc.ReadAt(got, off); !errors.Is(err, io.EOF) || n != 0 {
			t.Fatalf("off=%d: n=%d err=%v, want (0, io.EOF)", off, n, err)
		}
	}

	// Underlying truncation mid-read returns ErrTruncatedCiphertext.
	truncCBC, err := NewCBCReaderAt(bytes.NewReader(ct), int64(len(ct)), key)
	if err != nil {
		t.Fatal(err)
	}
	truncCBC.r = bytes.NewReader(ct[:16]) // simulate truncated disk read after open
	if _, err := truncCBC.ReadAt(make([]byte, 32), 0); !errors.Is(err, ErrTruncatedCiphertext) {
		t.Fatalf("truncated read err=%v, want ErrTruncatedCiphertext", err)
	}
}

func TestCBCReaderAtEmptyFilesAndPaddingValidation(t *testing.T) {
	var key [32]byte
	key[1] = 0x99

	// 1. 0-byte ciphertext -> PlaintextSize == 0.
	cbc0, err := NewCBCReaderAt(bytes.NewReader(nil), 0, key)
	if err != nil || cbc0.PlaintextSize() != 0 || !cbc0.HasValidatedPadding() {
		t.Fatalf("0-byte ciphertext: cbc=%+v err=%v", cbc0, err)
	}
	if n, err := cbc0.ReadAt(make([]byte, 4), 0); n != 0 || !errors.Is(err, io.EOF) {
		t.Fatalf("0-byte ReadAt: n=%d err=%v", n, err)
	}

	// 2. 16-byte ciphertext decrypting to [0x10]*16 -> PlaintextSize == 0.
	ctEmpty16 := encryptPKCS7CBC(t, key, nil)
	if len(ctEmpty16) != 16 {
		t.Fatalf("expected 16-byte padded empty ciphertext, got %d", len(ctEmpty16))
	}
	cbc16, err := NewCBCReaderAt(bytes.NewReader(ctEmpty16), 16, key)
	if err != nil || cbc16.PlaintextSize() != 0 || !cbc16.HasValidatedPadding() {
		t.Fatalf("16-byte all-0x10 ciphertext: cbc=%+v err=%v", cbc16, err)
	}

	// 3. 16-byte ciphertext where decrypted block has byte 15 == 0x10 but byte 0 != 0x10 MUST fail!
	badEmptyPlain := bytes.Repeat([]byte{0x10}, 16)
	badEmptyPlain[0] = 0x00
	ctBadEmpty16 := encryptRawCBC(t, key, badEmptyPlain)
	if _, err := NewCBCReaderAt(bytes.NewReader(ctBadEmpty16), 16, key); !errors.Is(err, ErrInvalidPadding) {
		t.Fatalf("corrupt 16-byte block err=%v, want ErrInvalidPadding", err)
	}

	// 4. All valid PKCS#7 padding lengths 1..16 (plain lengths 0..32).
	for plainLen := 0; plainLen <= 32; plainLen++ {
		p := bytes.Repeat([]byte{byte(plainLen + 1)}, plainLen)
		ct := encryptPKCS7CBC(t, key, p)
		c, err := NewCBCReaderAt(bytes.NewReader(ct), int64(len(ct)), key)
		if err != nil || c.PlaintextSize() != int64(plainLen) {
			t.Fatalf("plainLen=%d: c=%+v err=%v", plainLen, c, err)
		}
		if plainLen > 0 {
			out := make([]byte, plainLen)
			if _, err := c.ReadAt(out, 0); err != nil || !bytes.Equal(out, p) {
				t.Fatalf("plainLen=%d read mismatch: err=%v", plainLen, err)
			}
		}
	}

	// 5. Invalid padding bytes: pad=0, pad=17, and mismatched byte inside padding region.
	for _, badLast := range [][]byte{
		append(bytes.Repeat([]byte{0x00}, 15), 0x00),
		append(bytes.Repeat([]byte{0x11}, 15), 0x11),
		append(bytes.Repeat([]byte{0x04}, 12), 0x04, 0x03, 0x04, 0x04),
	} {
		ct := encryptRawCBC(t, key, badLast)
		if _, err := NewCBCReaderAt(bytes.NewReader(ct), int64(len(ct)), key); !errors.Is(err, ErrInvalidPadding) {
			t.Fatalf("bad padding %x accepted: err=%v", badLast, err)
		}
	}

	// 6. Unpadded Manifest.db variant (e.g. pymobiledevice3 re-encryption):
	// Strict NewCBCReaderAt MUST reject; explicit CBCPaddingNone succeeds with observable flag.
	rawPage := make([]byte, 4096)
	copy(rawPage, "SQLite format 3\x00")
	// Force final byte to 0x00 so PKCS#7 strictly rejects.
	rawPage[4095] = 0x00
	unpaddedCT := encryptRawCBC(t, key, rawPage)
	if _, err := NewCBCReaderAt(bytes.NewReader(unpaddedCT), int64(len(unpaddedCT)), key); !errors.Is(err, ErrInvalidPadding) {
		t.Fatalf("native NewCBCReaderAt silently swallowed unpadded ciphertext: err=%v", err)
	}
	unpaddedReader, err := NewCBCReaderAtWithOptions(bytes.NewReader(unpaddedCT), int64(len(unpaddedCT)), key, CBCOptions{PaddingMode: CBCPaddingNone})
	if err != nil {
		t.Fatalf("explicit CBCPaddingNone failed: %v", err)
	}
	if unpaddedReader.PaddingMode() != CBCPaddingNone || unpaddedReader.HasValidatedPadding() {
		t.Fatalf("CBCPaddingNone observability broken: mode=%d valid=%v", unpaddedReader.PaddingMode(), unpaddedReader.HasValidatedPadding())
	}
	if unpaddedReader.PlaintextSize() != 4096 {
		t.Fatalf("unpadded plainSize=%d, want 4096", unpaddedReader.PlaintextSize())
	}
	head := make([]byte, 16)
	if _, err := unpaddedReader.ReadAt(head, 0); err != nil || string(head) != "SQLite format 3\x00" {
		t.Fatalf("unpadded header read: %q err=%v", head, err)
	}

	// 7. Invalid ciphertext sizes and nil reader.
	if _, err := NewCBCReaderAt(nil, 16, key); !errors.Is(err, ErrNilReader) {
		t.Fatalf("nil reader err=%v", err)
	}
	for _, badSize := range []int64{-16, -1, 1, 15, 17, 31} {
		if _, err := NewCBCReaderAt(bytes.NewReader(nil), badSize, key); !errors.Is(err, ErrInvalidCiphertextSize) {
			t.Fatalf("badSize=%d err=%v", badSize, err)
		}
	}
}

func TestCBCReaderAtConcurrentRaceAndHTTPRange(t *testing.T) {
	var key [32]byte
	for i := range key {
		key[i] = byte(0xF0 - i)
	}
	plain := make([]byte, 64*1024+13)
	for i := range plain {
		plain[i] = byte((i*13 + 7) & 0xff)
	}
	ct := encryptPKCS7CBC(t, key, plain)

	cbc, err := NewCBCReaderAt(bytes.NewReader(ct), int64(len(ct)), key)
	if err != nil {
		t.Fatal(err)
	}

	// Concurrent ReadAt stress test (validates zero shared mutable cipher.BlockMode under -race).
	var wg sync.WaitGroup
	const workers = 16
	const iters = 64
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			buf := make([]byte, 4097)
			for i := 0; i < iters; i++ {
				off := int64((id*997 + i*313) % len(plain))
				readLen := 1 + ((id*17 + i*29) % len(buf))
				n, err := cbc.ReadAt(buf[:readLen], off)
				wantEnd := off + int64(readLen)
				if wantEnd > int64(len(plain)) {
					wantEnd = int64(len(plain))
					if !errors.Is(err, io.EOF) {
						t.Errorf("worker %d off=%d: want EOF, got %v", id, off, err)
						return
					}
				} else if err != nil {
					t.Errorf("worker %d off=%d: unexpected err %v", id, off, err)
					return
				}
				if !bytes.Equal(buf[:n], plain[off:wantEnd]) {
					t.Errorf("worker %d off=%d len=%d: corrupted concurrent decrypt", id, off, n)
					return
				}
			}
		}(w)
	}
	wg.Wait()

	// HTTP 206 Partial Content Range via CBCReadSeeker + http.ServeContent.
	req := httptest.NewRequest(http.MethodGet, "/media", nil)
	req.Header.Set("Range", "bytes=1000-1255")
	rr := httptest.NewRecorder()
	http.ServeContent(rr, req, "sample.bin", time.Unix(0, 0), cbc.NewReadSeeker())
	if rr.Code != http.StatusPartialContent {
		t.Fatalf("HTTP Range status=%d, want 206", rr.Code)
	}
	if !bytes.Equal(rr.Body.Bytes(), plain[1000:1256]) {
		t.Fatal("HTTP 206 Range body mismatch")
	}
}

func TestOpenEncryptedRegularFileRedlines(t *testing.T) {
	salt := bytes.Repeat([]byte{0x12}, 20)
	dpsl := bytes.Repeat([]byte{0x34}, 20)
	class3Key := bytes.Repeat([]byte{0x33}, 32)
	rawBag, _ := buildSyntheticKeybag(t, 1, "pw", salt, dpsl, 2, 2, nil, []testClassSpec{
		{class: 3, wrap: WrapPasscode, ktyp: KeyTypeAES, plainKey: class3Key},
	})
	bag, err := ParseKeybag(rawBag)
	if err != nil {
		t.Fatal(err)
	}
	unlocked, err := UnlockKeybag(context.Background(), bag, []byte("pw"))
	if err != nil {
		t.Fatal(err)
	}
	defer unlocked.Zeroize()

	var fileKey [32]byte
	for i := range fileKey {
		fileKey[i] = byte(i + 10)
	}
	rawEncKey := make([]byte, 44)
	binary.LittleEndian.PutUint32(rawEncKey[:4], 3)
	copy(rawEncKey[4:], testRFC3394Wrap(t, class3Key, fileKey[:]))

	zeroSize := int64(0)
	nonZeroSize := int64(100)

	// REDLINE: non-empty regular file in encrypted backup with EncryptionKey == nil MUST error (no plaintext fallback!).
	if _, err := OpenEncryptedRegularFile(bytes.NewReader([]byte("plaintext")), 9, 3, nil, &nonZeroSize, unlocked); !errors.Is(err, ErrMissingEncryptionKey) {
		t.Fatalf("missing key on non-empty regular file err=%v, want ErrMissingEncryptionKey", err)
	}
	// REDLINE: 0B disk file with declaredSize > 0 and nil key MUST error.
	if _, err := OpenEncryptedRegularFile(bytes.NewReader(nil), 0, 3, nil, &nonZeroSize, unlocked); !errors.Is(err, ErrMissingEncryptionKey) {
		t.Fatalf("missing key on declared non-zero file err=%v, want ErrMissingEncryptionKey", err)
	}
	// 0B disk file with nil key and declaredSize == 0 -> valid empty regular file.
	rf, err := OpenEncryptedRegularFile(bytes.NewReader(nil), 0, 3, nil, &zeroSize, unlocked)
	if err != nil || rf.PlaintextSize != 0 {
		t.Fatalf("0B empty file without key: rf=%+v err=%v", rf, err)
	}
	// 0B disk file with valid key and declaredSize > 0 -> ErrTruncatedCiphertext.
	if _, err := OpenEncryptedRegularFile(bytes.NewReader(nil), 0, 3, rawEncKey, &nonZeroSize, unlocked); !errors.Is(err, ErrTruncatedCiphertext) {
		t.Fatalf("0B ciphertext for non-zero declared file err=%v, want ErrTruncatedCiphertext", err)
	}
	// 0B disk file with valid key and declaredSize == 0 -> valid empty encrypted file.
	rf, err = OpenEncryptedRegularFile(bytes.NewReader(nil), 0, 3, rawEncKey, &zeroSize, unlocked)
	if err != nil || rf.PlaintextSize != 0 || !rf.Encrypted {
		t.Fatalf("0B empty file with key: rf=%+v err=%v", rf, err)
	}
	// 16B all-0x10 encrypted file -> valid empty encrypted file.
	ct16 := encryptPKCS7CBC(t, fileKey, nil)
	rf, err = OpenEncryptedRegularFile(bytes.NewReader(ct16), 16, 3, rawEncKey, &zeroSize, unlocked)
	if err != nil || rf.PlaintextSize != 0 || !rf.HasValidatedPadding {
		t.Fatalf("16B empty encrypted file: rf=%+v err=%v", rf, err)
	}
	// Normal encrypted file with drifted declaredSize uses exact PKCS#7 length P = C - pad.
	plain := []byte("real plaintext payload 123456789")
	ct := encryptPKCS7CBC(t, fileKey, plain)
	rf, err = OpenEncryptedRegularFile(bytes.NewReader(ct), int64(len(ct)), 3, rawEncKey, &nonZeroSize, unlocked)
	if err != nil || rf.PlaintextSize != int64(len(plain)) {
		t.Fatalf("normal encrypted file: rf=%+v err=%v", rf, err)
	}
	got := make([]byte, len(plain))
	if _, err := rf.ReaderAt.ReadAt(got, 0); err != nil || !bytes.Equal(got, plain) {
		t.Fatalf("decrypted content mismatch: %q err=%v", got, err)
	}
}

func TestVerifyCBCStreamPrimitives(t *testing.T) {
	var key [32]byte
	for i := range key {
		key[i] = byte(i + 5)
	}
	plain := make([]byte, 150*1024+19)
	for i := range plain {
		plain[i] = byte((i*7 + 3) & 0xff)
	}
	ct := encryptPKCS7CBC(t, key, plain)
	wantCTSHA1 := sha1.Sum(ct)
	wantPTSHA1 := sha1.Sum(plain)

	var sink bytes.Buffer
	res, err := VerifyCBCStream(context.Background(), bytes.NewReader(ct), int64(len(ct)), key, StreamVerifyOptions{
		PaddingMode:        CBCPaddingPKCS7,
		HashCiphertextSHA1: true,
		HashPlaintextSHA1:  true,
		PlaintextSink:      &sink,
	})
	if err != nil {
		t.Fatalf("VerifyCBCStream failed: %v", err)
	}
	if !res.PaddingValid || res.CiphertextBytes != int64(len(ct)) || res.PlaintextBytes != int64(len(plain)) {
		t.Fatalf("unexpected result: %+v", res)
	}
	if !res.HasCiphertextSHA1 || res.CiphertextSHA1 != wantCTSHA1 || !res.MatchesCiphertextDigest(wantCTSHA1[:]) || res.MatchesCiphertextDigest(wantPTSHA1[:]) {
		t.Fatalf("ciphertext SHA-1 mismatch: got=%x want=%x", res.CiphertextSHA1, wantCTSHA1)
	}
	if !res.HasPlaintextSHA1 || res.PlaintextSHA1 != wantPTSHA1 || !res.MatchesPlaintextDigest(wantPTSHA1[:]) || res.MatchesPlaintextDigest(wantCTSHA1[:]) {
		t.Fatalf("plaintext SHA-1 mismatch: got=%x want=%x", res.PlaintextSHA1, wantPTSHA1)
	}
	if !bytes.Equal(sink.Bytes(), plain) {
		t.Fatal("PlaintextSink output mismatch")
	}

	// One-byte streaming reads on 16-byte empty ciphertext and small multi-block ciphertext.
	ctEmpty16 := encryptPKCS7CBC(t, key, nil)
	resEmpty, err := VerifyCBCStream(context.Background(), iotest.OneByteReader(bytes.NewReader(ctEmpty16)), 16, key, StreamVerifyOptions{
		PaddingMode: CBCPaddingPKCS7,
	})
	if err != nil || !resEmpty.PaddingValid || resEmpty.PlaintextBytes != 0 {
		t.Fatalf("OneByteReader 16B empty: res=%+v err=%v", resEmpty, err)
	}

	// Truncation detection against expectedCipherSize (both block-aligned and non-block-aligned).
	if _, err := VerifyCBCStream(context.Background(), bytes.NewReader(ct[:len(ct)-16]), int64(len(ct)), key, StreamVerifyOptions{}); !errors.Is(err, ErrTruncatedCiphertext) {
		t.Fatalf("block-aligned truncated stream err=%v, want ErrTruncatedCiphertext", err)
	}
	if _, err := VerifyCBCStream(context.Background(), bytes.NewReader(ct[:len(ct)-1]), int64(len(ct)), key, StreamVerifyOptions{}); !errors.Is(err, ErrTruncatedCiphertext) {
		t.Fatalf("non-block-aligned truncated stream err=%v, want ErrTruncatedCiphertext", err)
	}

	// Short-writing PlaintextSink with nil error MUST return io.ErrShortWrite.
	shortCT := encryptPKCS7CBC(t, key, bytes.Repeat([]byte{'A'}, 16))
	if _, err := VerifyCBCStream(context.Background(), bytes.NewReader(shortCT), int64(len(shortCT)), key, StreamVerifyOptions{
		PlaintextSink: shortWriter{limit: 15},
	}); !errors.Is(err, io.ErrShortWrite) {
		t.Fatalf("short-writing sink err=%v, want io.ErrShortWrite", err)
	}

	// Cancellation detection (pre-cancelled, mid-Read cancelled, and final-Write cancelled).
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := VerifyCBCStream(ctx, bytes.NewReader(ct), int64(len(ct)), key, StreamVerifyOptions{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled stream err=%v, want context.Canceled", err)
	}

	// Cancel during r.Read -> must not emit plaintext to PlaintextSink.
	ctxRead, cancelRead := context.WithCancel(context.Background())
	var readCancelSink bytes.Buffer
	if _, err := VerifyCBCStream(ctxRead, &cancelOnReadReader{r: bytes.NewReader(shortCT), cancel: cancelRead}, int64(len(shortCT)), key, StreamVerifyOptions{
		PlaintextSink: &readCancelSink,
	}); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel during Read err=%v, want context.Canceled", err)
	}
	if readCancelSink.Len() != 0 {
		t.Fatalf("cancelled Read still wrote %d bytes to PlaintextSink", readCancelSink.Len())
	}

	// Cancel during final PlaintextSink.Write -> must return context.Canceled, not nil.
	ctxWrite, cancelWrite := context.WithCancel(context.Background())
	if _, err := VerifyCBCStream(ctxWrite, bytes.NewReader(shortCT), int64(len(shortCT)), key, StreamVerifyOptions{
		PlaintextSink: cancelOnWriteWriter{cancel: cancelWrite},
	}); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel during final Write err=%v, want context.Canceled", err)
	}

	// Consecutive (0, nil) reads must return io.ErrNoProgress rather than spinning forever.
	if _, err := VerifyCBCStream(context.Background(), zeroProgressReader{}, -1, key, StreamVerifyOptions{}); !errors.Is(err, io.ErrNoProgress) {
		t.Fatalf("zero-progress reader err=%v, want io.ErrNoProgress", err)
	}

	// io.ErrUnexpectedEOF from underlying Reader or ReaderAt must wrap ErrTruncatedCiphertext.
	if _, err := VerifyCBCStream(context.Background(), unexpectedEOFReader{data: ct[:16]}, int64(len(ct)), key, StreamVerifyOptions{}); !errors.Is(err, ErrTruncatedCiphertext) || !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("VerifyCBCStream UnexpectedEOF err=%v, want ErrTruncatedCiphertext wrapping io.ErrUnexpectedEOF", err)
	}
	if _, err := NewCBCReaderAt(unexpectedEOFReaderAt{data: ct[:16]}, int64(len(ct)), key); !errors.Is(err, ErrTruncatedCiphertext) || !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("NewCBCReaderAt UnexpectedEOF err=%v, want ErrTruncatedCiphertext wrapping io.ErrUnexpectedEOF", err)
	}
}

type unexpectedEOFReader struct {
	data []byte
	done bool
}

func (u unexpectedEOFReader) Read(p []byte) (int, error) {
	n := copy(p, u.data)
	return n, io.ErrUnexpectedEOF
}

type unexpectedEOFReaderAt struct{ data []byte }

func (u unexpectedEOFReaderAt) ReadAt(p []byte, off int64) (int, error) {
	return 0, io.ErrUnexpectedEOF
}

type cancelOnReadReader struct {
	r      io.Reader
	cancel context.CancelFunc
}

func (c *cancelOnReadReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.cancel()
	return n, err
}

type cancelOnWriteWriter struct{ cancel context.CancelFunc }

func (w cancelOnWriteWriter) Write(p []byte) (int, error) {
	w.cancel()
	return len(p), nil
}

type zeroProgressReader struct{}

func (zeroProgressReader) Read(p []byte) (int, error) { return 0, nil }

type shortWriter struct{ limit int }

func (w shortWriter) Write(p []byte) (int, error) {
	if len(p) > w.limit {
		return w.limit, nil
	}
	return len(p), nil
}

func BenchmarkCBCReaderAtSmallReads(b *testing.B) {
	var key [32]byte
	key[0] = 0x77
	plain := make([]byte, 64*1024)
	ct := encryptPKCS7CBC(b, key, plain)
	cbc, err := NewCBCReaderAt(bytes.NewReader(ct), int64(len(ct)), key)
	if err != nil {
		b.Fatal(err)
	}

	b.Run("1B", func(b *testing.B) {
		var dst [1]byte
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			if _, err := cbc.ReadAt(dst[:], 31); err != nil {
				b.Fatal(err)
			}
		}
	})

	b.Run("4KiB", func(b *testing.B) {
		dst := make([]byte, 4096)
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			if _, err := cbc.ReadAt(dst, 4096); err != nil {
				b.Fatal(err)
			}
		}
	})
}
