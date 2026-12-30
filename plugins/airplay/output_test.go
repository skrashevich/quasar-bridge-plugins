package main

import (
	"bytes"
	"testing"
	"testing/synctest"
	"time"
)

func TestPCMBurstIsPaced(t *testing.T) {
	for _, rate := range []int{44100, 48000} {
		synctest.Test(t, func(t *testing.T) {
			raw := bytes.Repeat([]byte{1, 2, 3, 4}, 6*rate)
			var out bytes.Buffer
			start := time.Now()
			pumpPCM(&out, bytes.NewReader(raw), rate)
			if elapsed := time.Since(start); elapsed < 5899*time.Millisecond || elapsed > 6*time.Second || !bytes.Equal(raw, out.Bytes()) {
				t.Fatal(elapsed, out.Len())
			}
		})
	}
}
