package audit

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
)

// Decoder reads events from JSON Lines and rejects anything outside the schema.
type Decoder struct {
	r     *bufio.Reader
	check func(Event) error
}

// NewDecoder reads events from a session's stored log.
func NewDecoder(r io.Reader) *Decoder {
	return &Decoder{r: bufio.NewReaderSize(r, MaxLine), check: Event.validateStored}
}

// NewSourceDecoder reads events that sentinel streams to the host.
func NewSourceDecoder(r io.Reader) *Decoder {
	return &Decoder{r: bufio.NewReaderSize(r, MaxLine), check: Event.validateSource}
}

// NewProxyDecoder reads decisions of an egress proxy.
func NewProxyDecoder(r io.Reader) *Decoder {
	return &Decoder{r: bufio.NewReaderSize(r, MaxLine), check: Event.validateProxy}
}

// Next returns the next event, io.EOF at a clean end, or io.ErrUnexpectedEOF after a partial line.
func (d *Decoder) Next() (Event, error) {
	line, err := d.r.ReadSlice('\n')
	switch {
	case errors.Is(err, bufio.ErrBufferFull):
		return Event{}, malformed("line is longer than %d bytes", MaxLine)
	case errors.Is(err, io.EOF) && len(line) > 0:
		return Event{}, io.ErrUnexpectedEOF
	case err != nil:
		return Event{}, err
	}

	dec := json.NewDecoder(bytes.NewReader(line))
	dec.DisallowUnknownFields()
	var e Event
	if err := dec.Decode(&e); err != nil {
		return Event{}, fmt.Errorf("%w: %w", ErrMalformed, err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return Event{}, malformed("more than one value on a line")
	}
	if err := d.check(e); err != nil {
		return Event{}, err
	}
	return e, nil
}
