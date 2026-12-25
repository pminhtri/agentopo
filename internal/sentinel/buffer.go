package sentinel

import (
	"cmp"
	"slices"
)

type entry struct {
	seq  uint64
	line []byte
}

// buffer keeps encoded events until they no longer fit. Sequence numbers never repeat,
// so a reader sees every loss as a jump in the sequence.
type buffer struct {
	maxBytes int
	bytes    int
	last     uint64
	// delivered is the highest sequence number already written to a stream.
	delivered uint64
	normal    []entry
	important []entry
}

func (b *buffer) add(line []byte, important bool) {
	b.last++
	b.bytes += len(line)
	queue := &b.normal
	if important {
		queue = &b.important
	}
	*queue = append(*queue, entry{seq: b.last, line: line})

	for b.bytes > b.maxBytes {
		b.evict()
	}
}

// evict prefers events the host already has, then ordinary ones, and drops important ones last.
func (b *buffer) evict() {
	queue := &b.important
	switch {
	case len(b.normal) > 0 && (b.normal[0].seq <= b.delivered || len(b.important) == 0 || b.important[0].seq > b.delivered):
		queue = &b.normal
	case len(b.important) == 0:
		return
	default:
	}
	b.bytes -= len((*queue)[0].line)
	(*queue)[0] = entry{}
	*queue = (*queue)[1:]
}

// after returns up to limit events that follow seq, in order.
func (b *buffer) after(seq uint64, limit int) []entry {
	normal, important := tail(b.normal, seq), tail(b.important, seq)
	out := make([]entry, 0, min(limit, len(normal)+len(important)))
	for len(out) < limit && len(normal)+len(important) > 0 {
		queue := &normal
		if len(normal) == 0 || (len(important) > 0 && important[0].seq < normal[0].seq) {
			queue = &important
		}
		out = append(out, (*queue)[0])
		*queue = (*queue)[1:]
	}
	return out
}

func tail(queue []entry, seq uint64) []entry {
	i, _ := slices.BinarySearchFunc(queue, seq+1, func(e entry, want uint64) int { return cmp.Compare(e.seq, want) })
	return queue[i:]
}
