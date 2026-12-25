package sentinel

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"time"

	"google.golang.org/protobuf/encoding/protowire"
)

// Message types and field numbers follow pkg/sentry/seccheck/points in the gVisor source.
const (
	msgSentryExec     = 3
	msgSentryTaskExit = 5
	msgSyscallRaw     = 6
	msgSyscallOpen    = 7

	wireVersion   = 1
	minHeaderSize = 8
	// gVisor sends each message as one packet, which its socket buffer keeps below this size.
	maxMessage = 300 << 10
)

var errWire = errors.New("malformed gVisor message")

// record is one trace message reduced to the fields sentinel uses.
type record struct {
	msgType uint16
	dropped uint32

	container string
	process   string
	cwd       string
	time      time.Time
	pid       uint32
	tid       uint32
	ppid      uint32

	path    string
	dirPath string
	dirFD   int64
	flags   uint64
	sysno   uint64
	errno   uint64
	// result is what the call returned, such as the number of the opened file.
	result uint64
}

func checkHandshake(data []byte) error {
	var version uint64
	err := eachField(data, func(num protowire.Number, value uint64, _ []byte) error {
		if num == 1 {
			version = value
		}
		return nil
	})
	if err != nil {
		return err
	}
	if version < wireVersion {
		return fmt.Errorf("%w: unsupported handshake version %d", errWire, version)
	}
	return nil
}

func handshakeReply() []byte {
	return protowire.AppendVarint(protowire.AppendTag(nil, 1, protowire.VarintType), wireVersion)
}

func parseMessage(data []byte) (record, error) {
	if len(data) < minHeaderSize {
		return record{}, fmt.Errorf("%w: short header", errWire)
	}
	// The header may grow, so its own size field says where the payload starts.
	size := int(binary.NativeEndian.Uint16(data))
	if size < minHeaderSize || size > len(data) {
		return record{}, fmt.Errorf("%w: header size %d", errWire, size)
	}
	r := record{
		msgType: binary.NativeEndian.Uint16(data[2:]),
		dropped: binary.NativeEndian.Uint32(data[4:]),
	}
	err := eachField(data[size:], func(num protowire.Number, value uint64, body []byte) error {
		if num == 1 {
			return r.readContext(body)
		}
		return r.readField(num, value, body)
	})
	return r, err
}

func (r *record) readField(num protowire.Number, value uint64, body []byte) error {
	switch r.msgType {
	case msgSentryExec:
		if num == 2 {
			r.path = string(body)
		}
	case msgSyscallOpen:
		switch num {
		case 2:
			return r.readExit(body)
		case 4:
			r.dirFD = int64(value) //nolint:gosec // Protobuf stores negative int64 values as two's complement.
		case 5:
			r.dirPath = string(body)
		case 6:
			r.path = string(body)
		case 7:
			r.flags = value
		default:
		}
	case msgSyscallRaw:
		switch num {
		case 2:
			return r.readExit(body)
		case 4:
			r.sysno = value
		default:
		}
	default:
	}
	return nil
}

func (r *record) readContext(data []byte) error {
	return eachField(data, func(num protowire.Number, value uint64, body []byte) error {
		switch num {
		case 1:
			if value > math.MaxInt64 {
				return fmt.Errorf("%w: time out of range", errWire)
			}
			r.time = time.Unix(0, int64(value)).UTC()
		case 2:
			r.tid = uint32(value) //nolint:gosec // Thread IDs are int32 in the source message.
		case 4:
			r.pid = uint32(value) //nolint:gosec // Process IDs are int32 in the source message.
		case 6:
			r.container = string(body)
		case 8:
			r.cwd = string(body)
		case 9:
			r.process = string(body)
		case 10:
			r.ppid = uint32(value) //nolint:gosec // Process IDs are int32 in the source message.
		default:
		}
		return nil
	})
}

func (r *record) readExit(data []byte) error {
	return eachField(data, func(num protowire.Number, value uint64, _ []byte) error {
		switch num {
		case 1:
			r.result = value
		case 2:
			r.errno = value
		default:
		}
		return nil
	})
}

func eachField(data []byte, visit func(num protowire.Number, value uint64, body []byte) error) error {
	for len(data) > 0 {
		num, typ, n := protowire.ConsumeTag(data)
		if n < 0 {
			return fmt.Errorf("%w: %w", errWire, protowire.ParseError(n))
		}
		data = data[n:]

		var (
			value uint64
			body  []byte
		)
		switch typ {
		case protowire.VarintType:
			value, n = protowire.ConsumeVarint(data)
		case protowire.BytesType:
			body, n = protowire.ConsumeBytes(data)
		default:
			n = protowire.ConsumeFieldValue(num, typ, data)
		}
		if n < 0 {
			return fmt.Errorf("%w: %w", errWire, protowire.ParseError(n))
		}
		data = data[n:]
		if err := visit(num, value, body); err != nil {
			return err
		}
	}
	return nil
}
