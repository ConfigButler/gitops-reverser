// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"strings"
	"testing"
	"time"
)

// The normal interactive path, which accessible mode does not exercise: the arrow keys move a
// select's cursor, and Enter takes the option under it.
func TestHuhAsker_ArrowKeysChooseAnOption(t *testing.T) {
	keys := &slowReader{chunks: []string{"\x1b[B", "\r"}}
	var out bytes.Buffer
	ask := &huhAsker{in: keys, out: &out}
	value := "first"
	done := make(chan error, 1)
	go func() {
		done <- ask.selectOne("Which?", "", []choice{{key: "first", value: "first"}, {key: "second", value: "second"}},
			&value)
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the form did not finish")
	}
	if value != "second" {
		t.Errorf("value = %q, want second; output:\n%s", value, strings.ToValidUTF8(out.String(), "?"))
	}
}

// slowReader hands over one key sequence per read, a little apart, as a person types.
type slowReader struct{ chunks []string }

func (r *slowReader) Read(p []byte) (int, error) {
	if len(r.chunks) == 0 {
		time.Sleep(50 * time.Millisecond)
		return 0, nil
	}
	time.Sleep(100 * time.Millisecond)
	n := copy(p, r.chunks[0])
	r.chunks = r.chunks[1:]
	return n, nil
}
