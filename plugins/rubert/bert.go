// Pure Go inference for the fixed cointegrated/rubert-tiny encoder.
// prepare.py writes the tensors in exactly the order read below.
package main

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"strings"
	"unicode"
)

const (
	width     = 312
	heads     = 12
	depth     = width / heads
	hidden    = 600
	words     = 29564
	rowBytes  = 4 + width/2
	maxTokens = 64
)

type dense struct{ weights, bias []float32 }
type norm struct{ weight, bias []float32 }
type block struct {
	q, k, v, out          dense
	norm1                 norm
	intermediate, project dense
	norm2                 norm
}
type encoder struct {
	vocab             map[string]int
	tokens            []byte
	position, segment []float32
	norm              norm
	blocks            [3]block
}

func loadEncoder(dir string) (*encoder, error) {
	raw, err := os.ReadFile(filepath.Join(dir, "vocab.txt"))
	if err != nil {
		return nil, err
	}
	m := &encoder{vocab: make(map[string]int, words)}
	lines := strings.Split(strings.TrimSuffix(string(raw), "\n"), "\n")
	if len(lines) != words {
		return nil, errors.New("invalid vocabulary")
	}
	for i, w := range lines {
		m.vocab[w] = i
	}
	file, err := os.Open(filepath.Join(dir, "model.bin"))
	if err != nil {
		return nil, err
	}
	defer file.Close()
	r := bufio.NewReader(file)
	var magic [8]byte
	if _, err = io.ReadFull(r, magic[:]); err != nil || string(magic[:]) != "QBERT01\n" {
		return nil, errors.New("invalid encoder header")
	}
	m.tokens = make([]byte, words*rowBytes)
	if _, err = io.ReadFull(r, m.tokens); err != nil {
		return nil, err
	}
	floats := func(n int) []float32 {
		f := make([]float32, n)
		if err == nil {
			err = binary.Read(r, binary.LittleEndian, f)
		}
		return f
	}
	readNorm := func() norm { return norm{floats(width), floats(width)} }
	linear := func(in, out int) dense {
		w := make([]float32, in*out)
		row := make([]byte, 4+in)
		for i := 0; i < out && err == nil; i++ {
			if _, err = io.ReadFull(r, row); err != nil {
				break
			}
			scale := math.Float32frombits(binary.LittleEndian.Uint32(row))
			for j, v := range row[4:] {
				w[i*in+j] = float32(int(v)-128) * scale
			}
		}
		return dense{w, floats(out)}
	}
	m.position = floats(512 * width)
	m.segment = floats(2 * width)
	m.norm = readNorm()
	for i := range m.blocks {
		m.blocks[i] = block{linear(width, width), linear(width, width), linear(width, width), linear(width, width), readNorm(), linear(width, hidden), linear(hidden, width), readNorm()}
	}
	if err != nil {
		return nil, fmt.Errorf("encoder tensors: %w", err)
	}
	if _, err := r.ReadByte(); err != io.EOF {
		return nil, errors.New("unexpected encoder data")
	}
	return m, nil
}

// Cased WordPiece with BERT punctuation splitting for Russian and Latin text.
// Never classify a truncated utterance.
func (m *encoder) tokenize(text string) []int {
	ids := []int{m.vocab["[CLS]"]}
	appendWord := func(w []rune) {
		if len(w) == 0 {
			return
		}
		before := len(ids)
		if len(w) > 100 {
			ids = append(ids, m.vocab["[UNK]"])
			return
		}
		for start := 0; start < len(w); {
			end := len(w)
			for ; end > start; end-- {
				part := string(w[start:end])
				if start > 0 {
					part = "##" + part
				}
				if id, ok := m.vocab[part]; ok {
					ids = append(ids, id)
					break
				}
			}
			if end == start {
				ids = append(ids[:before], m.vocab["[UNK]"])
				return
			}
			start = end
		}
	}
	var word []rune
	for _, r := range text {
		if unicode.IsSpace(r) || unicode.IsPunct(r) || r < 128 && unicode.IsSymbol(r) {
			appendWord(word)
			word = word[:0]
			if !unicode.IsSpace(r) {
				appendWord([]rune{r})
			}
		} else if !unicode.IsControl(r) && r != '�' {
			word = append(word, r)
		}
		if len(ids) >= maxTokens {
			return nil
		}
	}
	appendWord(word)
	if len(ids) <= 1 || len(ids) >= maxTokens {
		return nil
	}
	return append(ids, m.vocab["[SEP]"])
}

func dot(a, b []float32) float32 {
	b = b[:len(a)]
	var sum float32
	for i, x := range a {
		sum += x * b[i]
	}
	return sum
}
func (d dense) apply(dst, x []float32) {
	for i, b := range d.bias {
		dst[i] = b + dot(x, d.weights[i*len(x):])
	}
}
func (l norm) apply(x []float32) {
	var mean, variance float32
	for _, v := range x {
		mean += v
	}
	mean /= width
	for _, v := range x {
		variance += (v - mean) * (v - mean)
	}
	scale := float32(1 / math.Sqrt(float64(variance/width)+1e-12))
	for i, v := range x {
		x[i] = (v-mean)*scale*l.weight[i] + l.bias[i]
	}
}

type vector [width]float32

func (m *encoder) embed(ids []int) vector {
	n := len(ids)
	x := make([]vector, n)
	for i, id := range ids {
		row := m.tokens[id*rowBytes:][:rowBytes]
		scale := math.Float32frombits(binary.LittleEndian.Uint32(row))
		for j := range width {
			q := int(row[4+j/2]>>uint(4*(j%2))) & 15
			x[i][j] = float32(q-8)*scale + m.position[i*width+j] + m.segment[j]
		}
		m.norm.apply(x[i][:])
	}
	keys, values := make([]vector, n), make([]vector, n)
	for layer, b := range m.blocks {
		for i := range x {
			b.k.apply(keys[i][:], x[i][:])
			b.v.apply(values[i][:], x[i][:])
		}
		// Only CLS is used after the last attention layer.
		if layer == len(m.blocks)-1 {
			x = x[:1]
		}
		for i := range x {
			var query, attended, projected vector
			b.q.apply(query[:], x[i][:])
			for h := range heads {
				lo, hi := h*depth, (h+1)*depth
				var scores [maxTokens]float32
				peak := float32(-math.MaxFloat32)
				for j := range keys {
					scores[j] = dot(query[lo:hi], keys[j][lo:hi]) / float32(math.Sqrt(depth))
					peak = max(peak, scores[j])
				}
				var total float32
				for j := range keys {
					scores[j] = float32(math.Exp(float64(scores[j] - peak)))
					total += scores[j]
				}
				for j := range keys {
					s := scores[j] / total
					for k := lo; k < hi; k++ {
						attended[k] += s * values[j][k]
					}
				}
			}
			b.out.apply(projected[:], attended[:])
			for j := range width {
				x[i][j] += projected[j]
			}
			b.norm1.apply(x[i][:])
			var middle [hidden]float32
			b.intermediate.apply(middle[:], x[i][:])
			for j, v := range middle {
				middle[j] = v * 0.5 * (1 + float32(math.Erf(float64(v)/math.Sqrt2)))
			}
			b.project.apply(projected[:], middle[:])
			for j := range width {
				x[i][j] += projected[j]
			}
			b.norm2.apply(x[i][:])
		}
	}
	return x[0]
}
