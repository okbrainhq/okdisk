package pool

// MemberCapacity is what is known about the room on one member of a pool.
type MemberCapacity struct {
	Seq int
	// OK: the core's `capacity DIR …` answered for the member directory with a store that is
	// there (its totals are not zero). The six counters below are that answer. AvailableBytes is
	// what the core lets one upload into this directory take: the room on the store, limited by
	// the service's staging budget and reserve. It is a limit per upload, not a sum.
	OK                                    bool
	TotalBytes, FreeBytes, AvailableBytes int64
	TotalFiles, FreeFiles, AvailableFiles int64
	// Usable and StoreAvailableBytes come from the probe (MemberFacts.Usable and
	// MemberFacts.AvailableBytes): the member's store is online and writable, and the bytes
	// available on it. They are the values placement decides on (§3.4 "has room").
	Usable              bool
	StoreAvailableBytes int64
}

// Capacity is the capacity of a pool (plan §3.7 "Capacity").
type Capacity struct {
	// TotalBytes, FreeBytes and the file counters are the core's counters summed over the
	// members that answered.
	TotalBytes, FreeBytes int64
	TotalFiles, FreeFiles int64
	AvailableFiles        int64
	// AvailableBytes is what the pool can still take in all: on every member whose store is
	// online and writable, the store's available bytes minus the pool's reserve (placement
	// stops there), summed.
	AvailableBytes int64
	// LargestFileBytes is the largest single file that still fits. A file lives on one member,
	// so it is the room of the member with the most, and never more than the core allows one
	// upload into that member.
	LargestFileBytes int64
	// Members counts the members of the pool, MembersAvailable those that can take a file now.
	Members, MembersAvailable int
}

const maxInt63 = int64(^uint64(0) >> 1)

func satAdd(a, b int64) int64 {
	if b > 0 && a > maxInt63-b {
		return maxInt63
	}
	return a + b
}

// PoolCapacity computes the capacity of a pool from its members. reserve is the pool's
// reserve_bytes: a member takes a file only while `available_bytes - reserve_bytes >= size`
// (§3.4), so the reserve is not capacity.
//
// A member counts toward AvailableBytes and LargestFileBytes when it is Usable, its `capacity`
// answered (OK) and allows a write at all (AvailableBytes and AvailableFiles above zero: the
// core reports zero when the directory or the staging area cannot be written). A member that
// answered but cannot be written still counts toward the totals.
func PoolCapacity(members []MemberCapacity, reserve int64) Capacity {
	c := Capacity{Members: len(members)}
	if reserve < 0 {
		reserve = 0
	}
	for _, m := range members {
		if !m.OK {
			continue
		}
		c.TotalBytes = satAdd(c.TotalBytes, m.TotalBytes)
		c.FreeBytes = satAdd(c.FreeBytes, m.FreeBytes)
		c.TotalFiles = satAdd(c.TotalFiles, m.TotalFiles)
		c.FreeFiles = satAdd(c.FreeFiles, m.FreeFiles)
		if !m.Usable || m.AvailableBytes <= 0 || m.AvailableFiles <= 0 {
			continue
		}
		c.MembersAvailable++
		c.AvailableFiles = satAdd(c.AvailableFiles, m.AvailableFiles)
		room := m.StoreAvailableBytes - reserve
		if room < 0 {
			room = 0
		}
		c.AvailableBytes = satAdd(c.AvailableBytes, room)
		one := room
		if m.AvailableBytes < one {
			one = m.AvailableBytes
		}
		if one > c.LargestFileBytes {
			c.LargestFileBytes = one
		}
	}
	return c
}
