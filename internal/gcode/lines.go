package gcode

import (
	"bufio"
	"errors"
	"io"
)

// eachLine calls fn with every line of r, its trailing "\n" included, as
// Python's binary file iteration gives them. Lines have no length limit (a
// config line can be long). fn must not keep the slice; it returns false to
// stop early.
func eachLine(r io.Reader, fn func(line []byte) bool) error {
	br := bufio.NewReaderSize(r, 64*1024)
	var long []byte
	for {
		chunk, err := br.ReadSlice('\n')
		if errors.Is(err, bufio.ErrBufferFull) {
			long = append(long, chunk...)
			continue
		}
		line := chunk
		if long != nil {
			long = append(long, chunk...)
			line = long
		}
		if len(line) > 0 && !fn(line) {
			return nil
		}
		long = nil
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
	}
}
