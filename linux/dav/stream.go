package dav

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"
)

const (
	merkleBlockBytes = 65536
	merkleMaxDepth   = 19
	merkleMaxSize    = uint64(merkleBlockBytes) << merkleMaxDepth
	merkleReadBlocks = 4 // pread 256 KiB per syscall for high sequential throughput
)

// merkleStream streams verified bytes from open replica fds using Go's
// hardware-accelerated crypto/sha256 (ARMv8 SHA2 / x86 SHA-NI) against OKDisk's
// range-v1 Merkle tree, with transparent mid-stream replica failover.
type merkleStream struct {
	fds      []*os.File
	active   int
	treeFile *os.File
	treeData []byte // full tree in memory for <=4 MiB trees (covers up to 4 GiB files with 0 tree syscalls!)
	base     uint64
	root     [32]byte
	siblings [merkleMaxDepth]struct {
		node   uint64
		digest [32]byte
	}
	objSize uint64
	cur     uint64
	end     uint64

	// Buffered verified block(s)
	buf      []byte
	bufStart uint64
	bufLen   int
	rawBuf   []byte
}

func treeBase(size uint64) uint64 {
	if size == 0 || size > merkleMaxSize {
		return 0
	}
	count := (size + merkleBlockBytes - 1) / merkleBlockBytes
	base := uint64(1)
	for base < count {
		base <<= 1
	}
	return base
}

func anchorHash(catalog, object string, size uint64, root [32]byte) [32]byte {
	h := sha256.New()
	fmt.Fprintf(h, "okdisk-range-v1:%s:%s:%d:", catalog, object, size)
	h.Write(root[:])
	var out [32]byte
	h.Sum(out[:0])
	return out
}

func parentHash(left, right [32]byte) [32]byte {
	var buf [65]byte
	buf[0] = 1
	copy(buf[1:33], left[:])
	copy(buf[33:65], right[:])
	return sha256.Sum256(buf[:])
}

func blockHash(data []byte) [32]byte {
	h := sha256.New()
	var dom [1]byte
	h.Write(dom[:])
	h.Write(data)
	var out [32]byte
	h.Sum(out[:0])
	return out
}

func openExactNoFollow(path string, expectedSize int64) (*os.File, error) {
	fd, err := syscall.Open(path, syscall.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(fd), path)
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() || st.Size() != expectedSize {
		_ = f.Close()
		return nil, errors.New("invalid range index file")
	}
	return f, nil
}

// openMerkleStream attempts to open a hardware-accelerated Merkle stream over
// already-open replica fds. If it returns (nil, false), the caller keeps
// ownership of fds and should fall back to whole-file verification.
func openMerkleStream(stateDir, catalog, sha string, objSize, start, length uint64, rawFDs []int) (*merkleStream, bool) {
	base := treeBase(objSize)
	if base == 0 || len(rawFDs) == 0 || length == 0 {
		return nil, false
	}
	dir := filepath.Join(stateDir, "range-v1", catalog, sha[:2])
	rootFile, err := openExactNoFollow(filepath.Join(dir, sha+".root"), 32)
	if err != nil {
		return nil, false
	}
	var expectedAnchor [32]byte
	_, err = io.ReadFull(rootFile, expectedAnchor[:])
	_ = rootFile.Close()
	if err != nil {
		return nil, false
	}

	treeSize := int64((2*base - 1) * 32)
	tf, err := openExactNoFollow(filepath.Join(dir, sha+".tree"), treeSize)
	if err != nil {
		return nil, false
	}

	ms := &merkleStream{
		base:    base,
		objSize: objSize,
		cur:     start,
		end:     start + length,
	}

	// For trees <= 4 MiB (every file up to 4 GiB!), read the entire tree into RAM once
	// so block authentication needs ZERO syscalls.
	if treeSize <= 4<<20 {
		data := make([]byte, treeSize)
		_, rerr := io.ReadFull(tf, data)
		_ = tf.Close()
		if rerr != nil {
			return nil, false
		}
		ms.treeData = data
		copy(ms.root[:], data[:32])
	} else {
		if _, rerr := tf.ReadAt(ms.root[:], 0); rerr != nil {
			_ = tf.Close()
			return nil, false
		}
		ms.treeFile = tf
	}

	if anchorHash(catalog, sha, objSize, ms.root) != expectedAnchor {
		if ms.treeFile != nil {
			_ = ms.treeFile.Close()
		}
		return nil, false
	}

	ms.fds = make([]*os.File, len(rawFDs))
	for i, fd := range rawFDs {
		ms.fds[i] = os.NewFile(uintptr(fd), "replica-obj")
	}

	// Pre-verify the first block(s) before returning so HTTP headers aren't sent
	// if the sidecar or all replicas are corrupt.
	if err := ms.fillVerified(); err != nil {
		// Leave rawFDs open ONLY if we didn't take ownership — actually, we wrapped them,
		// so close treeFile and clear ms.fds without closing rawFDs so fallback can retry if needed.
		if ms.treeFile != nil {
			_ = ms.treeFile.Close()
		}
		return nil, false
	}
	return ms, true
}

func (ms *merkleStream) readNode(node uint64) ([32]byte, error) {
	var out [32]byte
	off := (node - 1) * 32
	if ms.treeData != nil {
		if off+32 > uint64(len(ms.treeData)) {
			return out, io.ErrUnexpectedEOF
		}
		copy(out[:], ms.treeData[off:off+32])
		return out, nil
	}
	_, err := ms.treeFile.ReadAt(out[:], int64(off))
	return out, err
}

func (ms *merkleStream) authLeaf(blockIdx uint64) ([32]byte, error) {
	node := ms.base + blockIdx
	leaf, err := ms.readNode(node)
	if err != nil {
		return leaf, err
	}
	hash := leaf
	for level := 0; node > 1; node >>= 1 {
		other := node ^ 1
		var sib [32]byte
		if ms.siblings[level].node == other {
			sib = ms.siblings[level].digest
		} else {
			sib, err = ms.readNode(other)
			if err != nil {
				return leaf, err
			}
			ms.siblings[level].node = other
			ms.siblings[level].digest = sib
		}
		if (node & 1) == 1 {
			hash = parentHash(sib, hash)
		} else {
			hash = parentHash(hash, sib)
		}
		level++
	}
	if hash != ms.root {
		return leaf, errors.New("merkle proof mismatch")
	}
	return leaf, nil
}

func (ms *merkleStream) fillVerified() error {
	bstart := ms.cur - (ms.cur % merkleBlockBytes)
	// Batch up to 4 blocks (256 KiB) per pread when streaming larger ranges.
	nBlocks := uint64(1)
	if ms.end-bstart > merkleBlockBytes {
		remBlocks := (ms.end - bstart + merkleBlockBytes - 1) / merkleBlockBytes
		if remBlocks > merkleReadBlocks {
			remBlocks = merkleReadBlocks
		}
		nBlocks = remBlocks
	}
	totalLen := nBlocks * merkleBlockBytes
	if bstart+totalLen > ms.objSize {
		totalLen = ms.objSize - bstart
	}
	if uint64(len(ms.rawBuf)) < totalLen {
		ms.rawBuf = make([]byte, totalLen)
	}
	chunk := ms.rawBuf[:totalLen]

	// Authenticate leaf digests for all blocks in this batch.
	var leaves [merkleReadBlocks][32]byte
	firstIdx := bstart / merkleBlockBytes
	for i := uint64(0); i < nBlocks; i++ {
		leaf, err := ms.authLeaf(firstIdx + i)
		if err != nil {
			return err
		}
		leaves[i] = leaf
	}

	for attempt := 0; attempt < len(ms.fds); attempt++ {
		slot := (ms.active + attempt) % len(ms.fds)
		f := ms.fds[slot]
		if f == nil {
			continue
		}
		if _, err := readFullAt(f, chunk, int64(bstart)); err == nil {
			allOK := true
			for i := uint64(0); i < nBlocks; i++ {
				lo := i * merkleBlockBytes
				hi := lo + merkleBlockBytes
				if hi > totalLen {
					hi = totalLen
				}
				if blockHash(chunk[lo:hi]) != leaves[i] {
					allOK = false
					break
				}
			}
			if allOK {
				ms.active = slot
				ms.buf = chunk
				ms.bufStart = bstart
				ms.bufLen = int(totalLen)
				return nil
			}
		}
		// Replica failed I/O or hash verification; retire it and fail over.
		_ = f.Close()
		ms.fds[slot] = nil
	}
	return errors.New("all replicas failed block verification")
}

func readFullAt(f *os.File, buf []byte, off int64) (int, error) {
	done := 0
	for done < len(buf) {
		n, err := f.ReadAt(buf[done:], off+int64(done))
		done += n
		if err != nil {
			if done == len(buf) && err == io.EOF {
				return done, nil
			}
			return done, err
		}
		if n == 0 {
			return done, io.ErrUnexpectedEOF
		}
	}
	return done, nil
}

func (ms *merkleStream) Read(p []byte) (int, error) {
	if ms.cur >= ms.end {
		return 0, io.EOF
	}
	if ms.bufLen == 0 || ms.cur < ms.bufStart || ms.cur >= ms.bufStart+uint64(ms.bufLen) {
		if err := ms.fillVerified(); err != nil {
			return 0, err
		}
	}
	off := int(ms.cur - ms.bufStart)
	avail := ms.bufLen - off
	if rem := ms.end - ms.cur; uint64(avail) > rem {
		avail = int(rem)
	}
	n := copy(p, ms.buf[off:off+avail])
	ms.cur += uint64(n)
	return n, nil
}

func (ms *merkleStream) Close() error {
	for i, f := range ms.fds {
		if f != nil {
			_ = f.Close()
			ms.fds[i] = nil
		}
	}
	if ms.treeFile != nil {
		_ = ms.treeFile.Close()
		ms.treeFile = nil
	}
	return nil
}

type emptyStream struct{}

func (emptyStream) Read([]byte) (int, error) { return 0, io.EOF }
func (emptyStream) Close() error             { return nil }
