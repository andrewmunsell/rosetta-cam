package media

import (
	"bufio"
	"bytes"
	"errors"
	"io"
)

const maxAU = 8 << 20

// The encoder inserts one access unit delimiter (NAL type 9) before each
// picture. Only publish when the next delimiter proves the picture complete.
// Never flush a partial final picture from a killed or broken encoder.
func readStream(r io.Reader, publish func([][]byte) error) error {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 64<<10), maxAU)
	scanner.Split(splitNAL)
	var au [][]byte
	var size int
	for scanner.Scan() {
		nal := scanner.Bytes()
		if len(nal) == 0 {
			continue
		}
		if nal[0]&31 == 9 && len(au) > 0 {
			if err := publish(au); err != nil {
				return err
			}
			au = nil
			size = 0
		}
		size += len(nal)
		if size > maxAU || len(au) >= 256 {
			return errors.New("encoder access unit too large")
		}
		au = append(au, bytes.Clone(nal))
	}
	if err := scanner.Err(); err != nil {
		return err
	}
	return io.ErrUnexpectedEOF
}

// Both three- and four-byte Annex B start codes end in 00 00 01. Extra
// zero bytes before a start code are padding, outside the NAL unit.
func splitNAL(data []byte, eof bool) (int, []byte, error) {
	if i := bytes.Index(data, []byte{0, 0, 1}); i >= 0 {
		return i + 3, bytes.TrimRight(data[:i], "\x00"), nil
	}
	if eof {
		return 0, nil, io.EOF
	}
	return 0, nil, nil
}
