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
	"sort"
	"strings"
	"sync"
	"unicode/utf16"

	"github.com/blevesearch/go-porterstemmer"
)

//go:embed dictionary.bin.gz
var embeddedDict []byte

var (
	loadOnce sync.Once
	words    map[string]int
	prefixes map[string]bool
	bigrams  map[uint64]int
)

const (
	catWhitespace = 0
	catHan        = 1
	catASCIILett  = 2
	catASCIIDigit = 3
	catDelimiter  = 4
	catFullLett   = 5
	catFullDigit  = 6
	catSurrogate  = 7
	catOther      = 8

	markerStart = "始##始"
	markerEnd   = "末##末"
	markerStr   = "未##串"
	markerNum   = "未##数"
	maxWordFreq = 2159997.0
)

func ensureLoaded() {
	loadOnce.Do(func() {
		gz, err := gzip.NewReader(bytes.NewReader(embeddedDict))
		if err != nil {
			panic("smartcn: open embedded dictionary: " + err.Error())
		}
		defer gz.Close()

		mustRead := func(v any) {
			if err := binary.Read(gz, binary.BigEndian, v); err != nil {
				panic("smartcn: decode embedded dictionary: " + err.Error())
			}
		}

		var wordCount int32
		mustRead(&wordCount)
		words = make(map[string]int, wordCount)
		prefixes = make(map[string]bool, wordCount)

		for i := int32(0); i < wordCount; i++ {
			var byteLen, freq int32
			mustRead(&byteLen)
			buf := make([]byte, byteLen)
			if _, err := io.ReadFull(gz, buf); err != nil {
				panic("smartcn: read word entry: " + err.Error())
			}
			mustRead(&freq)

			w := string(buf)
			words[w] = int(freq)
			runes := []rune(w)
			for k := 1; k < len(runes); k++ {
				prefixes[string(runes[:k])] = true
			}
		}

		var bigramCount int32
		mustRead(&bigramCount)
		bigrams = make(map[uint64]int, bigramCount)
		for i := int32(0); i < bigramCount; i++ {
			var h uint64
			var freq int32
			mustRead(&h)
			mustRead(&freq)
			bigrams[h] = int(freq)
		}
	})
}

func fnvUTF16Hash(s string) uint64 {
	h := uint64(0xcbf29ce484222325)
	for _, ch := range utf16.Encode([]rune(s)) {
		h = (h ^ uint64(ch&0xff)) * 1099511628211
		h = (h ^ uint64(ch>>8)) * 1099511628211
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
		return catASCIILett
	case r >= '0' && r <= '9':
		return catASCIIDigit
	case strings.ContainsRune(" \t\r\n　", r):
		return catWhitespace
	case (r >= 0x21 && r <= 0xBB) || (r >= 0x2010 && r <= 0x2642) || (r >= 0x3001 && r <= 0x301E):
		return catDelimiter
	case (r >= 0xFF21 && r <= 0xFF3A) || (r >= 0xFF41 && r <= 0xFF5A):
		return catFullLett
	case r >= 0xFF10 && r <= 0xFF19:
		return catFullDigit
	case r >= 0xFE30 && r <= 0xFF63:
		return catDelimiter
	default:
		return catOther
	}
}

type latticeNode struct {
	word  string
	raw   string
	start int
	end   int
	freq  int
	kind  int
}

// Tokens 对输入的中英文混合句子执行 HHMM Viterbi 最短路分词、全半角小写归一与 Porter 英文词干提取。
func Tokens(text string) []string {
	if strings.TrimSpace(text) == "" {
		return nil
	}
	ensureLoaded()

	var out []string
	start := 0
	for idx, r := range text {
		if strings.ContainsRune("。！？", r) {
			end := idx + len(string(r))
			out = append(out, segmentClause(text[start:end])...)
			start = end
		}
	}
	if start < len(text) {
		out = append(out, segmentClause(text[start:])...)
	}
	return out
}

func segmentClause(clause string) []string {
	runes := []rune(clause)
	if len(runes) == 0 {
		return nil
	}

	byStart := make(map[int][]latticeNode, len(runes)+2)
	addNode := func(word string, start, end, kind, freq int) {
		lo := max(0, start)
		hi := min(len(runes), end)
		byStart[start] = append(byStart[start], latticeNode{
			word:  word,
			raw:   string(runes[lo:hi]),
			start: start,
			end:   end,
			freq:  freq,
			kind:  kind,
		})
	}

	for i := 0; i < len(runes); {
		kind := charCategory(runes[i])
		switch kind {
		case catWhitespace:
			i++
		case catHan:
			w := string(runes[i])
			addNode(w, i, i+1, catHan, words[w])
			j := i + 1
			for prefixes[w] || words[w] > 0 {
				for j < len(runes) && charCategory(runes[j]) == catWhitespace {
					j++
				}
				if j >= len(runes) || charCategory(runes[j]) != catHan {
					break
				}
				w += string(runes[j])
				j++
				if freq, ok := words[w]; ok {
					addNode(w, i, j, catHan, freq)
				}
			}
			i++
		case catASCIILett, catFullLett, catASCIIDigit, catFullDigit:
			isLetter := kind == catASCIILett || kind == catFullLett
			hasFullWidth := kind == catFullLett || kind == catFullDigit
			j := i + 1
			for j < len(runes) {
				nextKind := charCategory(runes[j])
				nextLetter := nextKind == catASCIILett || nextKind == catFullLett
				nextDigit := nextKind == catASCIIDigit || nextKind == catFullDigit
				if (isLetter && nextLetter) || (!isLetter && nextDigit) {
					hasFullWidth = hasFullWidth || nextKind == catFullLett || nextKind == catFullDigit
					j++
				} else {
					break
				}
			}
			placeholder := markerStr
			if !isLetter {
				placeholder = markerNum
			}
			effKind := kind
			if hasFullWidth {
				if effKind == catASCIILett {
					effKind = catFullLett
				} else if effKind == catASCIIDigit {
					effKind = catFullDigit
				}
			}
			addNode(placeholder, i, j, effKind, words[placeholder])
			i = j
		case catDelimiter:
			addNode(string(runes[i]), i, i+1, kind, int(maxWordFreq))
			i++
		case catSurrogate:
			addNode(string(runes[i]), i, i+1, kind, 0)
			i++
		default:
			addNode(markerStr, i, i+1, kind, words[markerStr])
			i++
		}
	}

	byStart[-1] = []latticeNode{{word: markerStart, start: -1, end: 0, freq: words[markerStart]}}
	byStart[len(runes)] = []latticeNode{{word: markerEnd, start: len(runes), end: len(runes) + 1, freq: words[markerEnd]}}

	starts := make([]int, 0, len(byStart))
	for pos := range byStart {
		starts = append(starts, pos)
	}
	sort.Ints(starts)

	var nodes []latticeNode
	nodeIdxByStart := make(map[int][]int, len(starts))
	for _, pos := range starts {
		for _, n := range byStart[pos] {
			nodeIdxByStart[pos] = append(nodeIdxByStart[pos], len(nodes))
			nodes = append(nodes, n)
		}
	}

	// Viterbi 最短路动态规划求解最优词图切分路径
	dist := make([]float64, len(nodes))
	prev := make([]int, len(nodes))
	for idx := 1; idx < len(nodes); idx++ {
		dist[idx] = math.MaxFloat64
	}

	const tinySmooth = 1.0 / maxWordFreq
	for fromIdx, cur := range nodes {
		nextPosIdx := sort.SearchInts(starts, cur.end)
		if nextPosIdx >= len(starts) {
			continue
		}
		for _, toIdx := range nodeIdxByStart[starts[nextPosIdx]] {
			nxt := nodes[toIdx]
			biFreq := float64(bigrams[fnvUTF16Hash(cur.word+"@"+nxt.word)])
			prob := 0.1*(1.0+float64(cur.freq))/maxWordFreq +
				0.9*((1.0-tinySmooth)*biFreq/(1.0+float64(cur.freq))+tinySmooth)
			cost := -math.Log(prob)
			if dist[fromIdx]+cost < dist[toIdx] {
				dist[toIdx] = dist[fromIdx] + cost
				prev[toIdx] = fromIdx
			}
		}
	}

	var revPath []int
	for at := len(nodes) - 1; at != 0; at = prev[at] {
		revPath = append(revPath, at)
	}

	out := make([]string, 0, len(revPath))
	for idx := len(revPath) - 1; idx >= 0; idx-- {
		t := nodes[revPath[idx]]
		if t.start == len(runes) || t.kind == catDelimiter {
			continue
		}
		term := t.word
		if t.kind == catASCIILett || t.kind == catASCIIDigit || t.kind == catFullLett || t.kind == catFullDigit || t.kind == catOther {
			rawRunes := []rune(t.raw)
			for k, ch := range rawRunes {
				if (t.kind == catFullLett || t.kind == catFullDigit) && ch >= 0xFF10 {
					ch -= 0xFEE0
				}
				if ch >= 'A' && ch <= 'Z' {
					ch += 32
				}
				rawRunes[k] = ch
			}
			term = string(rawRunes)
		}
		stemmed := string(porterstemmer.StemWithoutLowerCasing([]rune(term)))
		if stemmed != "" {
			out = append(out, stemmed)
		}
	}
	return out
}
