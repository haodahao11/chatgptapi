package modelapi

import (
	"bufio"
	"bytes"
	"container/heap"
	_ "embed"
	"encoding/base64"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"math"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"unicode"

	"chatgptapi/internal/chatgpt"
)

// o200k_base.tiktoken 从本地 Python 环境使用的同版本词表复制而来，随 GO 二进制离线嵌入。
//
//go:embed o200k_base.tiktoken
var o200kBaseData []byte

var (
	o200kOnce        sync.Once
	o200kRanks       map[string]int
	o200kPattern     *regexp.Regexp
	o200kPieceCache  sync.Map
	o200kPieceStores atomic.Int64
)

const o200kPieceCacheMaxEntries = 8192

func initO200kTokenizer() {
	o200kOnce.Do(func() {
		o200kRanks = make(map[string]int, 200000)
		scanner := bufio.NewScanner(bytes.NewReader(o200kBaseData))
		scanner.Buffer(make([]byte, 64*1024), 16*1024*1024)
		for scanner.Scan() {
			line := strings.TrimSpace(scanner.Text())
			if line == "" {
				continue
			}
			separator := strings.LastIndexByte(line, ' ')
			if separator <= 0 || separator >= len(line)-1 {
				continue
			}
			decoded, err := base64.StdEncoding.DecodeString(line[:separator])
			if err != nil {
				continue
			}
			rank, err := strconv.Atoi(line[separator+1:])
			if err != nil {
				continue
			}
			o200kRanks[string(decoded)] = rank
		}
		o200kPattern = regexp.MustCompile(`(?:[^\r\n\p{L}\p{N}]?[\p{Lu}\p{Lt}\p{Lm}\p{Lo}\p{M}]*[\p{Ll}\p{Lm}\p{Lo}\p{M}]+(?i:'s|'t|'re|'ve|'m|'ll|'d)?|[^\r\n\p{L}\p{N}]?[\p{Lu}\p{Lt}\p{Lm}\p{Lo}\p{M}]+[\p{Ll}\p{Lm}\p{Lo}\p{M}]*(?i:'s|'t|'re|'ve|'m|'ll|'d)?|\p{N}{1,3}| ?[^\s\p{L}\p{N}]+[\r\n/]*|\s*[\r\n]+|\s+)`)
	})
}

type bpeNode struct {
	text       string
	prev, next int
	alive      bool
}

type bpeHeapItem struct {
	rank        int
	left, right int
}

type bpeHeap []bpeHeapItem

func (h bpeHeap) Len() int { return len(h) }
func (h bpeHeap) Less(i, j int) bool {
	if h[i].rank != h[j].rank {
		return h[i].rank < h[j].rank
	}
	if h[i].left != h[j].left {
		return h[i].left < h[j].left
	}
	return h[i].right < h[j].right
}
func (h bpeHeap) Swap(i, j int) { h[i], h[j] = h[j], h[i] }
func (h *bpeHeap) Push(x any)   { *h = append(*h, x.(bpeHeapItem)) }
func (h *bpeHeap) Pop() any {
	old := *h
	last := old[len(old)-1]
	*h = old[:len(old)-1]
	return last
}

func encodeO200kPiece(piece string) int {
	if cached, ok := o200kPieceCache.Load(piece); ok {
		return cached.(int)
	}
	if piece == "" {
		return 0
	}
	nodes := make([]bpeNode, 0, len(piece))
	for index := 0; index < len(piece); index++ {
		nodes = append(nodes, bpeNode{text: string([]byte{piece[index]}), prev: index - 1, next: index + 1, alive: true})
	}
	nodes[len(nodes)-1].next = -1
	queue := &bpeHeap{}
	heap.Init(queue)
	pushPair := func(left, right int) {
		if left < 0 || right < 0 || left >= len(nodes) || right >= len(nodes) || !nodes[left].alive || !nodes[right].alive || nodes[left].next != right {
			return
		}
		if rank, ok := o200kRanks[nodes[left].text+nodes[right].text]; ok {
			heap.Push(queue, bpeHeapItem{rank: rank, left: left, right: right})
		}
	}
	for index := 0; index+1 < len(nodes); index++ {
		pushPair(index, index+1)
	}
	for queue.Len() > 0 {
		item := heap.Pop(queue).(bpeHeapItem)
		if item.left < 0 || item.right < 0 || item.left >= len(nodes) || item.right >= len(nodes) || !nodes[item.left].alive || !nodes[item.right].alive || nodes[item.left].next != item.right {
			continue
		}
		merged := nodes[item.left].text + nodes[item.right].text
		rank, ok := o200kRanks[merged]
		if !ok || rank != item.rank {
			continue
		}
		nodes[item.left].text = merged
		rightNext := nodes[item.right].next
		nodes[item.left].next = rightNext
		nodes[item.right].alive = false
		if rightNext >= 0 {
			nodes[rightNext].prev = item.left
			pushPair(item.left, rightNext)
		}
		pushPair(nodes[item.left].prev, item.left)
	}
	count := 0
	for _, node := range nodes {
		if node.alive {
			count++
		}
	}
	if o200kPieceStores.Add(1) >= o200kPieceCacheMaxEntries {
		o200kPieceStores.Store(0)
		o200kPieceCache.Clear()
	}
	o200kPieceCache.Store(piece, count)
	return count
}

func o200kPretokenize(text string) []string {
	initO200kTokenizer()
	matches := o200kPattern.FindAllStringIndex(text, -1)
	pieces := make([]string, 0, len(matches))
	cursor := 0
	for _, match := range matches {
		if match[0] > cursor {
			pieces = append(pieces, text[cursor:match[0]])
		}
		pieces = append(pieces, text[match[0]:match[1]])
		cursor = match[1]
	}
	if cursor < len(text) {
		pieces = append(pieces, text[cursor:])
	}
	// Python 的 \s+(?!\S) 会把连续空白的最后一个字符留给后面的非空白片段。
	for index := 0; index+1 < len(pieces); index++ {
		piece := pieces[index]
		runes := []rune(piece)
		if len(runes) <= 1 || strings.ContainsAny(piece, "\r\n") {
			continue
		}
		allSpace := true
		for _, r := range runes {
			if !unicode.IsSpace(r) {
				allSpace = false
				break
			}
		}
		if !allSpace {
			continue
		}
		nextRunes := []rune(pieces[index+1])
		if len(nextRunes) == 0 || unicode.IsSpace(nextRunes[0]) {
			continue
		}
		last := runes[len(runes)-1]
		if last != ' ' && last != '\t' {
			continue
		}
		pieces[index] = string(runes[:len(runes)-1])
		pieces[index+1] = string(last) + pieces[index+1]
	}
	return pieces
}

func countTextTokens(text string, model string) int {
	_ = model
	if text == "" {
		return 0
	}
	total := 0
	for _, piece := range o200kPretokenize(text) {
		total += encodeO200kPiece(piece)
	}
	return total
}

func messageContentText(value any) string {
	switch content := value.(type) {
	case string:
		return content
	case []any:
		var builder strings.Builder
		for _, raw := range content {
			switch part := raw.(type) {
			case string:
				builder.WriteString(part)
			case map[string]any:
				kind := strings.TrimSpace(toText(part["type"]))
				if kind == "text" || kind == "input_text" || kind == "output_text" {
					builder.WriteString(toText(part["text"]))
				}
			}
		}
		return builder.String()
	default:
		return ""
	}
}

func toText(value any) string {
	if value == nil {
		return ""
	}
	if text, ok := value.(string); ok {
		return text
	}
	return ""
}

func countImageInputTokens(width, height int, detail string) int {
	if width <= 0 || height <= 0 {
		return 0
	}
	detail = strings.ToLower(strings.TrimSpace(detail))
	if detail == "" {
		detail = "auto"
	}
	const multiplier = 1.62
	if detail == "low" {
		return int(math.Ceil(256 * multiplier))
	}
	const patchSize = 32.0
	patchBudget, maxDimension := 2500.0, 2048.0
	scale := math.Min(1.0, maxDimension/math.Max(float64(width), float64(height)))
	resizedWidth := float64(width) * scale
	resizedHeight := float64(height) * scale
	patchCount := func(w, h float64) float64 {
		return math.Ceil(w/patchSize) * math.Ceil(h/patchSize)
	}
	if patchCount(resizedWidth, resizedHeight) > patchBudget {
		shrink := math.Sqrt((patchSize * patchSize * patchBudget) / (resizedWidth * resizedHeight))
		widthUnits := resizedWidth * shrink / patchSize
		heightUnits := resizedHeight * shrink / patchSize
		widthFloor, heightFloor := 1.0, 1.0
		if widthUnits > 0 {
			widthFloor = math.Floor(widthUnits) / widthUnits
		}
		if heightUnits > 0 {
			heightFloor = math.Floor(heightUnits) / heightUnits
		}
		adjusted := shrink * math.Min(widthFloor, heightFloor)
		resizedWidth *= adjusted
		resizedHeight *= adjusted
	}
	tokens := math.Min(patchCount(math.Max(1, resizedWidth), math.Max(1, resizedHeight)), patchBudget)
	return int(math.Ceil(tokens * multiplier))
}

func imagePartDimensions(part map[string]any) (int, int) {
	width, height := toInt(part["width"], 0), toInt(part["height"], 0)
	if width > 0 && height > 0 {
		return width, height
	}
	candidates := []string{}
	appendCandidate := func(value any) {
		if text, ok := value.(string); ok && strings.TrimSpace(text) != "" {
			candidates = append(candidates, strings.TrimSpace(text))
		}
	}
	appendCandidate(part["data"])
	if imageURL, ok := part["image_url"].(string); ok {
		appendCandidate(imageURL)
	} else if imageURL, ok := part["image_url"].(map[string]any); ok {
		appendCandidate(imageURL["url"])
	}
	appendCandidate(part["url"])
	if source, ok := part["source"].(map[string]any); ok {
		appendCandidate(source["data"])
	}
	for _, candidate := range candidates {
		payload := candidate
		if strings.HasPrefix(payload, "data:") {
			if comma := strings.IndexByte(payload, ','); comma >= 0 {
				payload = payload[comma+1:]
			}
		}
		decoded, err := base64.StdEncoding.DecodeString(payload)
		if err != nil || len(decoded) == 0 {
			continue
		}
		config, _, err := image.DecodeConfig(bytes.NewReader(decoded))
		if err == nil && config.Width > 0 && config.Height > 0 {
			return config.Width, config.Height
		}
	}
	return 0, 0
}

func responsesUsagePayload(messages []chatgpt.Message, text, model string) map[string]any {
	rawMessages := make([]any, 0, len(messages))
	inputImageTokens := 0
	for _, message := range messages {
		rawMessages = append(rawMessages, map[string]any{"role": message.Role, "content": message.Content})
		for _, image := range message.Images {
			inputImageTokens += countImageInputTokens(image.Width, image.Height, "auto")
		}
	}
	inputTextTokens, _ := countChatPromptTokens(rawMessages, model)
	outputTextTokens := countTextTokens(text, model)
	inputTotal := inputTextTokens + inputImageTokens
	return map[string]any{
		"input_tokens":  inputTotal,
		"output_tokens": outputTextTokens,
		"total_tokens":  inputTotal + outputTextTokens,
		"input_tokens_details": map[string]any{
			"text_tokens":   inputTextTokens,
			"image_tokens":  inputImageTokens,
			"cached_tokens": 0,
		},
		"output_tokens_details": map[string]any{
			"text_tokens":      outputTextTokens,
			"image_tokens":     0,
			"reasoning_tokens": 0,
		},
	}
}

func imageInputDataTokens(data []byte) int {
	if len(data) == 0 {
		return 0
	}
	config, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil || config.Width <= 0 || config.Height <= 0 {
		return 0
	}
	return countImageInputTokens(config.Width, config.Height, "auto")
}

func imageInputFileTokens(path string) int {
	file, err := os.Open(path)
	if err != nil {
		return 0
	}
	defer file.Close()
	config, _, err := image.DecodeConfig(file)
	if err != nil || config.Width <= 0 || config.Height <= 0 {
		return 0
	}
	return countImageInputTokens(config.Width, config.Height, "auto")
}

func imageUsagePayload(prompt, model string, inputImageTokens int, results []map[string]any, quality string) map[string]any {
	inputText := countTextTokens(prompt, model)
	outputImage := 0
	for _, item := range results {
		outputImage += countGeneratedImageTokens(toInt(item["width"], 0), toInt(item["height"], 0), quality)
	}
	inputTotal := inputText + inputImageTokens
	return map[string]any{
		"input_tokens":  inputTotal,
		"output_tokens": outputImage,
		"total_tokens":  inputTotal + outputImage,
		"input_tokens_details": map[string]any{
			"text_tokens":   inputText,
			"image_tokens":  inputImageTokens,
			"cached_tokens": 0,
		},
		"output_tokens_details": map[string]any{
			"text_tokens":      0,
			"image_tokens":     outputImage,
			"reasoning_tokens": 0,
		},
	}
}

func countChatPromptTokens(messages []any, model string) (int, int) {
	textTokens := 0
	imageTokens := 0
	for _, rawMessage := range messages {
		message, _ := rawMessage.(map[string]any)
		if message == nil {
			continue
		}
		textTokens += 3
		for key, value := range message {
			if key == "content" {
				if parts, ok := value.([]any); ok {
					textTokens += countTextTokens(messageContentText(parts), model)
					for _, rawPart := range parts {
						part, _ := rawPart.(map[string]any)
						if part == nil {
							continue
						}
						partType := strings.ToLower(strings.TrimSpace(toText(part["type"])))
						if partType != "image" && partType != "image_url" && partType != "input_image" {
							continue
						}
						detail := strings.ToLower(strings.TrimSpace(toText(part["detail"])))
						if detail == "" {
							detail = "auto"
						}
						width, height := imagePartDimensions(part)
						imageTokens += countImageInputTokens(width, height, detail)
					}
					continue
				}
			}
			if text, ok := value.(string); ok {
				textTokens += countTextTokens(text, model)
			}
			if key == "name" {
				textTokens++
			}
		}
	}
	return textTokens + 3, imageTokens
}

func chatCompletionUsage(messages []any, completion, model string) map[string]any {
	promptText, promptImage := countChatPromptTokens(messages, model)
	completionText := countTextTokens(completion, model)
	promptTotal := promptText + promptImage
	return map[string]any{
		"prompt_tokens":     promptTotal,
		"completion_tokens": completionText,
		"total_tokens":      promptTotal + completionText,
		"prompt_tokens_details": map[string]any{
			"text_tokens":   promptText,
			"image_tokens":  promptImage,
			"cached_tokens": 0,
		},
		"completion_tokens_details": map[string]any{
			"text_tokens":      completionText,
			"image_tokens":     0,
			"reasoning_tokens": 0,
		},
	}
}
