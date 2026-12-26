package ioscrypto

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/subtle"
	"errors"
	"fmt"
	"io"
	"sync"
)

// CBCPaddingMode selects how the final AES-256-CBC block is interpreted.
type CBCPaddingMode int

const (
	// CBCPaddingPKCS7 requires standard PKCS#7 padding on non-empty ciphertexts (native iOS format).
	// A 16-byte ciphertext yields PlaintextSize() == 0 only after decryption confirms all 16 bytes
	// equal 0x10.
	CBCPaddingPKCS7 CBCPaddingMode = iota

	// CBCPaddingNone treats the ciphertext as raw block-aligned AES-256-CBC without PKCS#7 padding.
	// This is an explicit opt-in for third-party tools (such as pymobiledevice3) that re-encrypt
	// Manifest.db without PKCS#7 padding. Native PKCS#7 failures are never silently swallowed.
	CBCPaddingNone
)

// CBCOptions configures NewCBCReaderAtWithOptions.
type CBCOptions struct {
	PaddingMode CBCPaddingMode
}

const (
	cbcTinyReadMaxCipher  = 128
	cbcSmallReadMaxCipher = 4096
	cbcChunkCipherBytes   = 32 << 10
)

// cbcSmallBufPool reuses 4 KiB + 16B scratch buffers for small random reads (such as SQLite
// 4 KiB pages) so ReadAt avoids repeatedly allocating 4 KiB buffers on the heap. Every buffer
// is cleared via clear() before being returned to the pool.
var cbcSmallBufPool = sync.Pool{
	New: func() any {
		return new([aes.BlockSize + cbcSmallReadMaxCipher]byte)
	},
}

// CBCReaderAt provides O(1) random-access AES-256-CBC decryption (zero 16-byte IV for block 0;
// ciphertext block k-1 as IV for block k) over an underlying io.ReaderAt.
//
// Security distinction: AES-256-CBC is NOT an authenticated encryption mode. Successful
// construction and ReadAt calls prove only block alignment and (in CBCPaddingPKCS7 mode) valid
// final-block PKCS#7 padding — they do NOT authenticate ciphertext integrity against bit flips
// or tampering in earlier blocks.
//
// Concurrency safety: CBCReaderAt holds only an immutable cipher.Block and creates a fresh
// local cipher.BlockMode per ReadAt call. ReadAt is safe for concurrent use by multiple
// goroutines provided the underlying io.ReaderAt is safe for concurrent ReadAt calls.
//
// Random-read amplification: any single ReadAt of length n reads at most n + 46 bytes from the
// underlying io.ReaderAt (at most 16 bytes for the preceding IV block, plus up to 15 bytes of
// start alignment and up to 15 bytes of end alignment).
//
// Memory-clearing note: the key parameter copy is cleared immediately after aes.NewCipher,
// while expanded AES round keys inside Go's crypto/aes cipher.Block remain on the heap until GC.
type CBCReaderAt struct {
	block       cipher.Block
	r           io.ReaderAt
	cipherSize  int64
	plainSize   int64
	paddingMode CBCPaddingMode
	padValid    bool
}

// NewCBCReaderAt creates a strict PKCS#7 CBCReaderAt over r with ciphertext size cipherSize.
func NewCBCReaderAt(r io.ReaderAt, cipherSize int64, key [32]byte) (*CBCReaderAt, error) {
	defer clear(key[:])
	return NewCBCReaderAtWithOptions(r, cipherSize, key, CBCOptions{PaddingMode: CBCPaddingPKCS7})
}

// NewCBCReaderAtWithOptions creates a CBCReaderAt with explicit padding options.
func NewCBCReaderAtWithOptions(r io.ReaderAt, cipherSize int64, key [32]byte, opts CBCOptions) (*CBCReaderAt, error) {
	defer clear(key[:])
	if r == nil {
		return nil, ErrNilReader
	}
	if opts.PaddingMode != CBCPaddingPKCS7 && opts.PaddingMode != CBCPaddingNone {
		return nil, fmt.Errorf("%w: unsupported CBC padding mode %d", ErrInvalidPadding, opts.PaddingMode)
	}
	if cipherSize < 0 || cipherSize%aes.BlockSize != 0 {
		return nil, fmt.Errorf("%w: %d", ErrInvalidCiphertextSize, cipherSize)
	}
	block, err := aes.NewCipher(key[:])
	if err != nil {
		return nil, err
	}

	c := &CBCReaderAt{
		block:       block,
		r:           r,
		cipherSize:  cipherSize,
		paddingMode: opts.PaddingMode,
	}

	if cipherSize == 0 {
		c.plainSize = 0
		c.padValid = opts.PaddingMode == CBCPaddingPKCS7
		return c, nil
	}

	if opts.PaddingMode == CBCPaddingNone {
		c.plainSize = cipherSize
		c.padValid = false
		return c, nil
	}

	// Validate the final block's PKCS#7 padding in constant time to derive exact plaintext length.
	// A 16-byte ciphertext yields plainSize == 0 ONLY when all 16 decrypted bytes equal 0x10.
	var iv [aes.BlockSize]byte
	var lastBlock [aes.BlockSize]byte
	defer func() {
		clear(iv[:])
		clear(lastBlock[:])
	}()

	if cipherSize == aes.BlockSize {
		if err := readExactAt(r, lastBlock[:], 0); err != nil {
			return nil, err
		}
	} else {
		var tail [2 * aes.BlockSize]byte
		defer clear(tail[:])
		if err := readExactAt(r, tail[:], cipherSize-2*aes.BlockSize); err != nil {
			return nil, err
		}
		copy(iv[:], tail[:aes.BlockSize])
		copy(lastBlock[:], tail[aes.BlockSize:])
	}

	var lastPlain [aes.BlockSize]byte
	defer clear(lastPlain[:])
	mode := cipher.NewCBCDecrypter(block, iv[:])
	mode.CryptBlocks(lastPlain[:], lastBlock[:])

	pad, ok := validatePKCS7PadConstantTime(lastPlain)
	if !ok {
		return nil, ErrInvalidPadding
	}
	c.plainSize = cipherSize - int64(pad)
	c.padValid = true
	return c, nil
}

// PlaintextSize returns the exact decrypted plaintext length in bytes.
func (c *CBCReaderAt) PlaintextSize() int64 { return c.plainSize }

// CiphertextSize returns the underlying ciphertext length in bytes.
func (c *CBCReaderAt) CiphertextSize() int64 { return c.cipherSize }

// PaddingMode reports the configured CBCPaddingMode.
func (c *CBCReaderAt) PaddingMode() CBCPaddingMode { return c.paddingMode }

// HasValidatedPadding reports whether PKCS#7 final-block padding was validated on open.
// Returns false when opened with CBCPaddingNone.
func (c *CBCReaderAt) HasValidatedPadding() bool { return c.padValid }

// ReadAt decrypts len(p) plaintext bytes starting at offset off into p, implementing io.ReaderAt.
func (c *CBCReaderAt) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, ErrNegativeOffset
	}
	if off >= c.plainSize {
		return 0, io.EOF
	}
	if len(p) == 0 {
		return 0, nil
	}

	// Compute available plaintext without risking off + int64(len(p)) overflow.
	avail := c.plainSize - off
	want := len(p)
	shortEOF := false
	if int64(want) > avail {
		want = int(avail)
		shortEOF = true
	}

	end := off + int64(want)
	firstBlock := off / aes.BlockSize
	startCipher := firstBlock * aes.BlockSize
	lastBlock := (end - 1) / aes.BlockSize
	endCipher := (lastBlock + 1) * aes.BlockSize
	totalCipher := endCipher - startCipher

	// Fast path for small reads (including 1-byte Range probes and 4 KiB SQLite pages):
	// tiny reads allocate only the exact required bytes; larger reads up to 4 KiB reuse
	// a cleared pooled buffer, executing in a single underlying ReadAt call.
	if totalCipher <= cbcSmallReadMaxCipher {
		readLen := int(totalCipher)
		if firstBlock > 0 {
			readLen += aes.BlockSize
		}

		var work []byte
		if readLen <= cbcTinyReadMaxCipher {
			work = make([]byte, readLen)
			defer clear(work)
		} else {
			pooled := cbcSmallBufPool.Get().(*[aes.BlockSize + cbcSmallReadMaxCipher]byte)
			work = pooled[:readLen]
			defer func() {
				clear(work)
				cbcSmallBufPool.Put(pooled)
			}()
		}

		var iv [aes.BlockSize]byte
		defer clear(iv[:])

		var ct []byte
		if firstBlock == 0 {
			ct = work
			if err := readExactAt(c.r, ct, 0); err != nil {
				return 0, err
			}
		} else {
			if err := readExactAt(c.r, work, startCipher-aes.BlockSize); err != nil {
				return 0, err
			}
			copy(iv[:], work[:aes.BlockSize])
			ct = work[aes.BlockSize:]
		}

		mode := cipher.NewCBCDecrypter(c.block, iv[:])
		mode.CryptBlocks(ct, ct)

		skip := int(off - startCipher)
		n := copy(p[:want], ct[skip:skip+want])
		if shortEOF {
			return n, io.EOF
		}
		return n, nil
	}

	// Streaming path for larger reads: bounded 32 KiB + 16B scratch buffer.
	buf := make([]byte, aes.BlockSize+cbcChunkCipherBytes)
	defer clear(buf)

	var mode cipher.BlockMode
	copied := 0
	curCipher := startCipher
	skip := int(off - startCipher)

	for curCipher < endCipher {
		chunkCipher := endCipher - curCipher
		if chunkCipher > cbcChunkCipherBytes {
			chunkCipher = cbcChunkCipherBytes
		}

		var ct []byte
		if mode == nil {
			var iv [aes.BlockSize]byte
			if firstBlock == 0 {
				ct = buf[:int(chunkCipher)]
				if err := readExactAt(c.r, ct, curCipher); err != nil {
					clear(iv[:])
					return copied, err
				}
			} else {
				readSlice := buf[:aes.BlockSize+int(chunkCipher)]
				if err := readExactAt(c.r, readSlice, curCipher-aes.BlockSize); err != nil {
					clear(iv[:])
					return copied, err
				}
				copy(iv[:], readSlice[:aes.BlockSize])
				ct = readSlice[aes.BlockSize:]
			}
			mode = cipher.NewCBCDecrypter(c.block, iv[:])
			clear(iv[:])
		} else {
			ct = buf[:int(chunkCipher)]
			if err := readExactAt(c.r, ct, curCipher); err != nil {
				return copied, err
			}
		}

		mode.CryptBlocks(ct, ct)
		availChunk := ct[skip:]
		skip = 0
		need := want - copied
		if len(availChunk) > need {
			availChunk = availChunk[:need]
		}
		copied += copy(p[copied:], availChunk)
		curCipher += chunkCipher
	}

	if shortEOF {
		return copied, io.EOF
	}
	return copied, nil
}

// NewReadSeeker returns an io.ReadSeeker + io.ReaderAt over the full decrypted plaintext,
// suitable for passing directly to http.ServeContent for HTTP 206 Range serving.
func (c *CBCReaderAt) NewReadSeeker() *CBCReadSeeker {
	return &CBCReadSeeker{
		sr: io.NewSectionReader(c, 0, c.plainSize),
	}
}

// CBCReadSeeker wraps a CBCReaderAt with independent cursor state for Read and Seek.
type CBCReadSeeker struct {
	sr *io.SectionReader
}

func (s *CBCReadSeeker) Read(p []byte) (int, error)            { return s.sr.Read(p) }
func (s *CBCReadSeeker) Seek(off int64, wh int) (int64, error) { return s.sr.Seek(off, wh) }
func (s *CBCReadSeeker) ReadAt(p []byte, off int64) (int, error) {
	return s.sr.ReadAt(p, off)
}
func (s *CBCReadSeeker) Size() int64 { return s.sr.Size() }

// readExactAt reads exactly len(buf) bytes from r starting at off, tolerating partial reads
// and an io.EOF returned alongside the final byte. Returns ErrTruncatedCiphertext if r reaches
// EOF before len(buf) bytes are obtained.
func readExactAt(r io.ReaderAt, buf []byte, off int64) error {
	total := 0
	for total < len(buf) {
		n, err := r.ReadAt(buf[total:], off+int64(total))
		if n < 0 || n > len(buf)-total {
			return fmt.Errorf("%w: invalid ReadAt byte count %d", ErrTruncatedCiphertext, n)
		}
		total += n
		if total == len(buf) {
			if err == nil || err == io.EOF {
				return nil
			}
			return err
		}
		if err != nil {
			if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
				return fmt.Errorf("%w: short read at offset %d (got %d of %d bytes): %w", ErrTruncatedCiphertext, off, total, len(buf), err)
			}
			return err
		}
		if n == 0 {
			return io.ErrNoProgress
		}
	}
	return nil
}

// validatePKCS7PadConstantTime checks in constant time that block ends with a valid PKCS#7
// padding sequence of length 1..16 where every padding byte equals the padding length.
// Both arguments to subtle.ConstantTimeLessOrEq are guaranteed non-negative for all byte inputs.
func validatePKCS7PadConstantTime(block [aes.BlockSize]byte) (int, bool) {
	pad := int(block[aes.BlockSize-1])
	validRange := subtle.ConstantTimeLessOrEq(1, pad) & subtle.ConstantTimeLessOrEq(pad, aes.BlockSize)
	allMatch := 1
	for i := 0; i < aes.BlockSize; i++ {
		// Position i is within the final pad bytes iff (aes.BlockSize - i) <= pad.
		inPad := subtle.ConstantTimeLessOrEq(aes.BlockSize-i, pad)
		eq := subtle.ConstantTimeByteEq(block[i], byte(pad))
		allMatch &= (1 - inPad) | eq
	}
	if (validRange & allMatch) != 1 {
		return 0, false
	}
	return pad, true
}
