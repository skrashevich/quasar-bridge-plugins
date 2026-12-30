package main

import (
	"bytes"
	"encoding/binary"
	"errors"

	"github.com/skrashevich/quasar-bridge/pkg/platform/audio"
)

// VER0201 starts a fresh Opus stream for each HTTP body. The first and last
// packets can contain decoder priming and padding, even for an 80 ms body.
func capturePCM(body []byte) ([]byte, error) {
	if !bytes.HasPrefix(body, []byte("OggS")) {
		return decode(body)
	}
	pcm, err := audio.Decode(body)
	if err != nil {
		return nil, err
	}
	le := binary.LittleEndian
	var skip, end uint64
	for page := 0; len(body) > 0; page++ {
		if len(body) < 27 || string(body[:4]) != "OggS" {
			return nil, errors.New("bad ogg page")
		}
		head := 27 + int(body[26])
		if head > len(body) {
			return nil, errors.New("short ogg header")
		}
		size := head
		for _, n := range body[27:head] {
			size += int(n)
		}
		if size > len(body) {
			return nil, errors.New("short ogg page")
		}
		if page == 0 && size >= head+19 && string(body[head:head+8]) == "OpusHead" {
			skip = uint64(le.Uint16(body[head+10:]))
		}
		if body[5]&4 != 0 {
			if size != len(body) {
				return nil, errors.New("multiple streams in capture chunk")
			}
			end = le.Uint64(body[6:])
		}
		body = body[size:]
	}
	if end == 0 {
		end = uint64(len(pcm)/2) * 3
	}
	if skip >= end || end > uint64(len(pcm)/2)*3 {
		return nil, errors.New("invalid opus duration")
	}
	return pcm[skip/3*2 : end/3*2], nil
}

// The Xiaomi client keeps streaming until the server reports an endpoint.
// Count samples, not requests: chunk size and cadence vary on this firmware.
type endpoint struct{ samples, speech, quiet int }

const frameBytes = 320 * 2 // 20 ms at 16 kHz

func voiced(frame []byte) bool {
	count := len(frame) / 2
	var power int64
	for len(frame) >= 2 {
		sample := int64(int16(binary.LittleEndian.Uint16(frame)))
		power += sample * sample
		frame = frame[2:]
	}
	return power > int64(count)*200*200
}

// The keyword detector can fire before the last syllable ends. Remove only
// a short leading remnant separated from the command by a clear pause.
// With no pause the complete post-keyword audio must reach the recognizer.
func afterKeyword(pcm []byte) []byte {
	quiet := 0
	for pos := 0; pos+frameBytes <= len(pcm); pos += frameBytes {
		if !voiced(pcm[pos : pos+frameBytes]) {
			quiet++
			continue
		}
		if quiet >= 15 {
			return pcm[pos-10*frameBytes:]
		} // retain 200 ms pre-roll
		if pos >= 9*frameBytes {
			break
		}
		quiet = 0
	}
	return pcm
}

func (e *endpoint) feed(pcm []byte) bool {
	for len(pcm) >= 2 {
		frame := pcm[:min(len(pcm), frameBytes)]
		n := len(frame) / 2
		e.samples += n
		if voiced(frame) {
			e.speech += n
			e.quiet = 0
		} else {
			e.quiet += n
		}
		pcm = pcm[len(frame):]
	}
	// Require 120 ms of speech and 700 ms of trailing quiet. Stop even if
	// the microphone went silent or never reached the threshold.
	return e.samples >= 16000*28 || e.samples >= 16000*5 && e.speech < 1920 ||
		e.samples >= 24000 && e.speech >= 1920 && e.quiet >= 11200
}
