// Package smartcn 实现纯 Go 无 CGO 依赖的隐马尔可夫（HHMM）中文智能分词与 Porter 英文词干提取。
// 内嵌词典与二元转移频次表源自 Apache Lucene SmartChineseAnalyzer（Apache License 2.0，详见同目录 LICENSE 与 NOTICE）。
package smartcn

import (
	"bytes"
	"compress/gzip"
	_ "embed"
	"encoding/binary"
	"io"
	"math"
	"slices"
	"strings"
	"sync"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/blevesearch/go-porterstemmer"
)

//go:embed dictionary.bin.gz
var embeddedDict []byte

type dictionary struct {
	words    map[string]int
	prefixes map[string]bool
	bigrams  map[uint64]int
}

var loadDictionary = sync.OnceValue(readDictionary)

const (
	catWhitespace = iota
	catHan
	catLetter
	catDigit
	catDelimiter
	catSurrogate
	catOther

	markerStart = "始##始"
	markerEnd   = "末##末"
	markerStr   = "未##串"
	markerNum   = "未##数"
	maxWordFreq = 2159997.0
)

func readDictionary() *dictionary {
	gz, err := gzip.NewReader(bytes.NewReader(embeddedDict))
	if err != nil {
		panic("smartcn: open embedded dictionary: " + err.Error())
	}
	defer gz.Close()
	read := func(buf []byte) {
		if _, err := io.ReadFull(gz, buf); err != nil {
			panic("smartcn: decode embedded dictionary: " + err.Error())
		}
	}
	var header [8]byte
	readInt := func() int {
		read(header[:4])
		return int(int32(binary.BigEndian.Uint32(header[:4])))
	}
	count := readInt()
	d := &dictionary{words: make(map[string]int, count), prefixes: make(map[string]bool, count)}
	var buf []byte
	for range count {
		size := readInt()
		if cap(buf) < size {
			buf = make([]byte, size)
		}
		read(buf[:size])
		word := string(buf[:size])
		d.words[word] = readInt()
		for offset := range word {
			if offset != 0 {
				d.prefixes[word[:offset]] = true
			}
		}
	}
	count = readInt()
	d.bigrams = make(map[uint64]int, count)
	for range count {
		read(header[:])
		key := binary.BigEndian.Uint64(header[:])
		d.bigrams[key] = readInt()
	}
	return d
}

// 与词典保持一致，依次散列每个 UTF-16 码元的低、高字节，避免拼接二元词和临时切片。
const fnvOffset uint64 = 0xcbf29ce484222325

func hashUnit(h uint64, ch rune) uint64 {
	const prime = 1099511628211
	h = (h ^ uint64(ch&0xff)) * prime
	return (h ^ uint64(ch>>8)) * prime
}

func hashUTF16(h uint64, word string) uint64 {
	for _, ch := range word {
		if ch > 0xffff {
			hi, lo := utf16.EncodeRune(ch)
			h = hashUnit(h, hi)
			ch = lo
		}
		h = hashUnit(h, ch)
	}
	return h
}

func charCategory(r rune) int {
	switch {
	case r > 0xFFFF:
		return catSurrogate
	case r >= 0x4E00 && r <= 0x9FA5:
		return catHan
	case (r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z'):
		return catLetter
	case r >= '0' && r <= '9':
		return catDigit
	case strings.ContainsRune(" \t\r\n　", r):
		return catWhitespace
	case (r >= 0x21 && r <= 0xBB) || (r >= 0x2010 && r <= 0x2642) || (r >= 0x3001 && r <= 0x301E):
		return catDelimiter
	case (r >= 0xFF21 && r <= 0xFF3A) || (r >= 0xFF41 && r <= 0xFF5A):
		return catLetter
	case r >= 0xFF10 && r <= 0xFF19:
		return catDigit
	case r >= 0xFE30 && r <= 0xFF63:
		return catDelimiter
	default:
		return catOther
	}
}

type latticeNode struct {
	word       string
	start, end int
	freq, kind int
}

// Tokens 按句执行 HHMM Viterbi 分词和 Porter 词干提取。
func Tokens(text string) []string {
	if strings.TrimSpace(text) == "" {
		return nil
	}
	d := loadDictionary()
	var out []string
	start := 0
	for i, r := range text {
		if r == '。' || r == '！' || r == '？' {
			end := i + utf8.RuneLen(r)
			out = d.segment(out, []rune(text[start:end]))
			start = end
		}
	}
	if start < len(text) {
		out = d.segment(out, []rune(text[start:]))
	}
	return out
}

// 节点按起点和词长递增。offsets[p] 指向 p 处或其后首个非空白节点。
func (d *dictionary) lattice(text []rune) ([]latticeNode, []int) {
	nodes := make([]latticeNode, 0, 2*len(text)+2)
	nodes = append(nodes, latticeNode{word: markerStart, start: -1, freq: d.words[markerStart]})
	offsets := make([]int, len(text)+1)
	for i := 0; i < len(text); {
		offsets[i] = len(nodes)
		kind := charCategory(text[i])
		switch kind {
		case catWhitespace:
			i++
		case catHan:
			nodes = d.appendHan(nodes, text, i)
			i++
		case catLetter, catDigit:
			end := i + 1
			for end < len(text) && charCategory(text[end]) == kind {
				end++
			}
			word := markerStr
			if kind == catDigit {
				word = markerNum
			}
			nodes = append(nodes, latticeNode{word: word, start: i, end: end, freq: d.words[word], kind: kind})
			i = end
		default:
			word, freq := markerStr, d.words[markerStr]
			if kind == catDelimiter {
				word, freq = string(text[i]), int(maxWordFreq)
			} else if kind == catSurrogate {
				word, freq = string(text[i]), 0
			}
			nodes = append(nodes, latticeNode{word: word, start: i, end: i + 1, freq: freq, kind: kind})
			i++
		}
	}
	offsets[len(text)] = len(nodes)
	nodes = append(nodes, latticeNode{word: markerEnd, start: len(text), end: len(text) + 1, freq: d.words[markerEnd]})
	return nodes, offsets
}

func (d *dictionary) appendHan(nodes []latticeNode, text []rune, start int) []latticeNode {
	word := string(text[start])
	nodes = append(nodes, latticeNode{word: word, start: start, end: start + 1, kind: catHan, freq: d.words[word]})
	for j := start + 1; j < len(text) && d.prefixes[word]; j++ {
		if charCategory(text[j]) == catWhitespace {
			continue
		}
		if charCategory(text[j]) != catHan {
			break
		}
		word += string(text[j])
		if freq, ok := d.words[word]; ok {
			nodes = append(nodes, latticeNode{word: word, start: start, end: j + 1, kind: catHan, freq: freq})
		}
	}
	return nodes
}

func (d *dictionary) shortestPath(nodes []latticeNode, offsets []int) []int {
	const tinySmooth = 1.0 / maxWordFreq
	dist := make([]float64, len(nodes))
	prev := make([]int, len(nodes))
	for i := 1; i < len(nodes); i++ {
		dist[i] = math.MaxFloat64
	}
	for from, cur := range nodes[:len(nodes)-1] {
		first := offsets[cur.end]
		prefix := hashUnit(hashUTF16(fnvOffset, cur.word), '@')
		freq := 1.0 + float64(cur.freq)
		for to := first; to < len(nodes) && nodes[to].start == nodes[first].start; to++ {
			biFreq := float64(d.bigrams[hashUTF16(prefix, nodes[to].word)])
			prob := 0.1*freq/maxWordFreq + 0.9*((1.0-tinySmooth)*biFreq/freq+tinySmooth)
			if cost := dist[from] - math.Log(prob); cost < dist[to] {
				dist[to], prev[to] = cost, from
			}
		}
	}
	return prev
}

func (d *dictionary) segment(out []string, text []rune) []string {
	nodes, offsets := d.lattice(text)
	prev := d.shortestPath(nodes, offsets)
	start := len(out)
	for i := prev[len(nodes)-1]; i != 0; i = prev[i] {
		node := nodes[i]
		if node.kind == catDelimiter {
			continue
		}
		if term := node.term(text); term != "" {
			out = append(out, term)
		}
	}
	slices.Reverse(out[start:])
	return out
}

func (n latticeNode) term(text []rune) string {
	if n.kind == catHan || n.kind == catSurrogate {
		return n.word
	}
	// 回溯路径的片段彼此不重叠，直接在本句私有的 rune 切片上归一化。
	raw := text[n.start:n.end]
	for i, ch := range raw {
		if (n.kind == catLetter || n.kind == catDigit) && ch >= 0xFF10 {
			ch -= 0xFEE0
		}
		if ch >= 'A' && ch <= 'Z' {
			ch += 'a' - 'A'
		}
		raw[i] = ch
	}
	return string(porterstemmer.StemWithoutLowerCasing(raw[:len(raw):len(raw)]))
}
