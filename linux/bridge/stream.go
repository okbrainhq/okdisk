package bridge

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"syscall"
)

const (
	// BlockBytes is the unit the range-v1 tree authenticates.
	BlockBytes         = 65536
	merkleMaxDepth     = 19
	merkleMaxSize      = uint64(BlockBytes) << merkleMaxDepth
	merkleReadBlocks   = 4 // pread 256 KiB per syscall for high sequential throughput
	merkleMemTreeCap   = 4 << 20
)

// ErrMerkleProof is returned by a Merkle stream when the .tree sidecar fails authentication
// against the anchored root (corrupt or truncated .tree). Callers that have not started writing
// an HTTP body can fall back to whole-file verification and sidecar repair.
var ErrMerkleProof = errors.New("merkle proof mismatch")

// merkleStream streams verified bytes from open replica fds using Go's
// hardware-accelerated crypto/sha256 (ARMv8 SHA2 / x86 SHA-NI) against OKDisk's
// range-v1 Merkle tree, with transparent mid-stream replica failover.
//
// Replica fds and treeFD are kept as raw ints (never wrapped in os.File) so ownership
// transfer and failure fallback never race with finalizers or double-close an fd.
type merkleStream struct {
	fds      []int
	active   int
	treeFD   int
	treeData []byte // full tree in memory for <=4 MiB trees on large reads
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
	count := (size + BlockBytes - 1) / BlockBytes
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

func preadFull(fd int, buf []byte, off int64) error {
	done := 0
	for done < len(buf) {
		n, err := syscall.Pread(fd, buf[done:], off+int64(done))
		if err == syscall.EINTR {
			continue
		}
		if n > 0 {
			done += n
		}
		if err != nil {
			return err
		}
		if n == 0 {
			return io.ErrUnexpectedEOF
		}
	}
	return nil
}

// openMerkleStream attempts to open a hardware-accelerated Merkle stream over
// already-open replica fds. If it returns (nil, false), rawFDs are untouched and
// the caller retains full ownership of them for fallback or closing.
func openMerkleStream(openRange func(catalog, sha string, treeSize uint64) (int, int, bool),
	catalog, sha string, objSize, start, length uint64, rawFDs []int) (*merkleStream, bool) {
	base := treeBase(objSize)
	if base == 0 || len(rawFDs) == 0 || length == 0 || length > objSize || start > objSize-length {
		return nil, false
	}
	treeSize := (2*base - 1) * 32
	rootFD, treeFD, ok := openRange(catalog, sha, treeSize)
	if !ok {
		return nil, false
	}

	var expectedAnchor [32]byte
	rerr := preadFull(rootFD, expectedAnchor[:], 0)
	_ = syscall.Close(rootFD)
	if rerr != nil {
		_ = syscall.Close(treeFD)
		return nil, false
	}

	ms := &merkleStream{
		treeFD:  -1,
		base:    base,
		objSize: objSize,
		cur:     start,
		end:     start + length,
	}

	// Cache small/frequently-read trees in RAM; for small range requests on huge trees
	// use pread directly instead of allocating up to 4 MiB per request.
	loadMem := treeSize <= merkleMemTreeCap && (treeSize <= BlockBytes || length > merkleReadBlocks*BlockBytes)
	if loadMem {
		data := make([]byte, treeSize)
		terr := preadFull(treeFD, data, 0)
		_ = syscall.Close(treeFD)
		if terr != nil {
			return nil, false
		}
		ms.treeData = data
		copy(ms.root[:], data[:32])
	} else {
		if terr := preadFull(treeFD, ms.root[:], 0); terr != nil {
			_ = syscall.Close(treeFD)
			return nil, false
		}
		ms.treeFD = treeFD
	}

	if anchorHash(catalog, sha, objSize, ms.root) != expectedAnchor {
		if ms.treeFD >= 0 {
			_ = syscall.Close(ms.treeFD)
			ms.treeFD = -1
		}
		return nil, false
	}

	ms.fds = make([]int, len(rawFDs))
	copy(ms.fds, rawFDs)

	// Pre-verify the first block(s) with closeBad=false so rawFDs remain valid
	// and owned by the caller if initial verification fails.
	if err := ms.fillVerified(false); err != nil {
		ms.fds = nil
		if ms.treeFD >= 0 {
			_ = syscall.Close(ms.treeFD)
			ms.treeFD = -1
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
			return out, ErrMerkleProof
		}
		copy(out[:], ms.treeData[off:off+32])
		return out, nil
	}
	if ms.treeFD < 0 {
		return out, ErrMerkleProof
	}
	if err := preadFull(ms.treeFD, out[:], int64(off)); err != nil {
		return out, ErrMerkleProof
	}
	return out, nil
}

func (ms *merkleStream) authLeaf(blockIdx uint64) ([32]byte, error) {
	node := ms.base + blockIdx
	leaf, err := ms.readNode(node)
	if err != nil {
		return leaf, err
	}
	hash := leaf
	for level := 0; node > 1; node >>= 1 {
		if level >= merkleMaxDepth {
			return leaf, ErrMerkleProof
		}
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
		return leaf, ErrMerkleProof
	}
	return leaf, nil
}

func (ms *merkleStream) fillVerified(closeBad bool) error {
	bstart := ms.cur - (ms.cur % BlockBytes)
	// Batch up to 4 blocks (256 KiB) per pread when streaming larger ranges.
	nBlocks := uint64(1)
	if ms.end-bstart > BlockBytes {
		remBlocks := (ms.end - bstart + BlockBytes - 1) / BlockBytes
		if remBlocks > merkleReadBlocks {
			remBlocks = merkleReadBlocks
		}
		nBlocks = remBlocks
	}
	totalLen := nBlocks * BlockBytes
	if bstart+totalLen > ms.objSize {
		totalLen = ms.objSize - bstart
	}
	if uint64(len(ms.rawBuf)) < totalLen {
		ms.rawBuf = make([]byte, totalLen)
	}
	chunk := ms.rawBuf[:totalLen]

	// Authenticate leaf digests for all blocks in this batch.
	var leaves [merkleReadBlocks][32]byte
	firstIdx := bstart / BlockBytes
	for i := uint64(0); i < nBlocks; i++ {
		leaf, err := ms.authLeaf(firstIdx + i)
		if err != nil {
			return err
		}
		leaves[i] = leaf
	}

	for attempt := 0; attempt < len(ms.fds); attempt++ {
		slot := (ms.active + attempt) % len(ms.fds)
		fd := ms.fds[slot]
		if fd < 0 {
			continue
		}
		if err := preadFull(fd, chunk, int64(bstart)); err == nil {
			allOK := true
			for i := uint64(0); i < nBlocks; i++ {
				lo := i * BlockBytes
				hi := lo + BlockBytes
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
		if closeBad {
			_ = syscall.Close(fd)
			ms.fds[slot] = -1
		}
	}
	return errors.New("all replicas failed block verification")
}

func (ms *merkleStream) Read(p []byte) (int, error) {
	if ms.cur >= ms.end {
		return 0, io.EOF
	}
	if ms.bufLen == 0 || ms.cur < ms.bufStart || ms.cur >= ms.bufStart+uint64(ms.bufLen) {
		if err := ms.fillVerified(true); err != nil {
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
	for i, fd := range ms.fds {
		if fd >= 0 {
			_ = syscall.Close(fd)
			ms.fds[i] = -1
		}
	}
	ms.fds = nil
	if ms.treeFD >= 0 {
		_ = syscall.Close(ms.treeFD)
		ms.treeFD = -1
	}
	return nil
}

type emptyStream struct{}

func (emptyStream) Read([]byte) (int, error) { return 0, io.EOF }
func (emptyStream) Close() error             { return nil }
