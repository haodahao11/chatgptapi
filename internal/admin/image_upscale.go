package admin

import (
	"bytes"
	"image"
	"image/color"
	"image/gif"
	"image/jpeg"
	"image/png"
	"math"
	"strconv"
	"strings"
)

const maxUpscaleDimension = 8192

func parseTargetSize(value string) (int, int, bool) {
	text := strings.ToLower(strings.TrimSpace(value))
	if text == "" || text == "auto" {
		return 0, 0, false
	}
	parts := strings.Split(text, "x")
	if len(parts) != 2 {
		return 0, 0, false
	}
	width, err1 := strconv.Atoi(strings.TrimSpace(parts[0]))
	height, err2 := strconv.Atoi(strings.TrimSpace(parts[1]))
	if err1 != nil || err2 != nil || width < 10 || height < 10 || width > maxUpscaleDimension || height > maxUpscaleDimension {
		return 0, 0, false
	}
	return width, height, true
}

// MaybeUpscaleImage 在开启图片放大且请求尺寸大于原图时执行 Lanczos3 重采样。
func (s *Store) MaybeUpscaleImage(data []byte, requestedSize string) []byte {
	if len(data) == 0 {
		return data
	}
	effective, _, _, _ := s.settingsSnapshot()
	if effective["image_upscale_enabled"] != true {
		return data
	}
	engine := textValue(effective["image_upscale_engine"])
	if engine != "sharp_lanczos3" && engine != "pillow_lanczos" {
		return data
	}
	targetWidth, targetHeight, ok := parseTargetSize(requestedSize)
	if !ok {
		return data
	}
	src, format, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return data
	}
	bounds := src.Bounds()
	if bounds.Dx() >= targetWidth && bounds.Dy() >= targetHeight {
		return data
	}
	// Go 端使用原生 Lanczos3。Pillow 选项保留 reducing_gap=3.0 的预缩小，
	// Sharp 选项直接重采样，因此无需在运行时安装 Node、Sharp 或 Pillow。
	resampleSource := src
	if engine == "pillow_lanczos" {
		resampleSource = reduceForPillowLanczos(src, targetWidth, targetHeight)
	}
	resized := resizeLanczos3(resampleSource, targetWidth, targetHeight)
	var buffer bytes.Buffer
	switch strings.ToLower(format) {
	case "jpeg", "jpg":
		if err := jpeg.Encode(&buffer, resized, &jpeg.Options{Quality: 95}); err != nil {
			return data
		}
	case "gif":
		if err := gif.Encode(&buffer, resized, nil); err != nil {
			return data
		}
	default:
		if err := png.Encode(&buffer, resized); err != nil {
			return data
		}
	}
	if buffer.Len() == 0 {
		return data
	}
	return buffer.Bytes()
}

type imageSampleWeight struct {
	index  int
	weight float64
}

func lanczos3(value float64) float64 {
	value = math.Abs(value)
	if value == 0 {
		return 1
	}
	if value >= 3 {
		return 0
	}
	return (math.Sin(math.Pi*value) / (math.Pi * value)) * (math.Sin(math.Pi*value/3) / (math.Pi * value / 3))
}

func lanczosAxisWeights(sourceSize, targetSize int) [][]imageSampleWeight {
	weights := make([][]imageSampleWeight, targetSize)
	scale := float64(sourceSize) / float64(targetSize)
	filterScale := math.Max(scale, 1)
	radius := 3 * filterScale
	for targetIndex := 0; targetIndex < targetSize; targetIndex++ {
		center := (float64(targetIndex)+0.5)*scale - 0.5
		start := int(math.Ceil(center - radius))
		end := int(math.Floor(center + radius))
		current := make([]imageSampleWeight, 0, end-start+1)
		total := 0.0
		for sourceIndex := start; sourceIndex <= end; sourceIndex++ {
			weight := lanczos3((float64(sourceIndex)-center)/filterScale) / filterScale
			if weight == 0 {
				continue
			}
			clamped := sourceIndex
			if clamped < 0 {
				clamped = 0
			} else if clamped >= sourceSize {
				clamped = sourceSize - 1
			}
			current = append(current, imageSampleWeight{index: clamped, weight: weight})
			total += weight
		}
		if total != 0 {
			for index := range current {
				current[index].weight /= total
			}
		}
		weights[targetIndex] = current
	}
	return weights
}

func resizeLanczos3(src image.Image, width, height int) *image.NRGBA {
	dst := image.NewNRGBA(image.Rect(0, 0, width, height))
	bounds := src.Bounds()
	sourceWidth, sourceHeight := bounds.Dx(), bounds.Dy()
	if sourceWidth <= 0 || sourceHeight <= 0 {
		return dst
	}
	xWeights := lanczosAxisWeights(sourceWidth, width)
	yWeights := lanczosAxisWeights(sourceHeight, height)
	horizontalRows := make(map[int][][4]float64)
	for y := 0; y < height; y++ {
		vertical := yWeights[y]
		neededRows := make(map[int]bool, len(vertical))
		for _, weight := range vertical {
			neededRows[weight.index] = true
		}
		for sourceY := range horizontalRows {
			if !neededRows[sourceY] {
				delete(horizontalRows, sourceY)
			}
		}
		for sourceY := range neededRows {
			if _, exists := horizontalRows[sourceY]; exists {
				continue
			}
			row := make([][4]float64, width)
			for x := 0; x < width; x++ {
				channels := [4]float64{}
				for _, weight := range xWeights[x] {
					pixel := color.NRGBAModel.Convert(src.At(bounds.Min.X+weight.index, bounds.Min.Y+sourceY)).(color.NRGBA)
					channels[0] += float64(pixel.R) * weight.weight
					channels[1] += float64(pixel.G) * weight.weight
					channels[2] += float64(pixel.B) * weight.weight
					channels[3] += float64(pixel.A) * weight.weight
				}
				row[x] = channels
			}
			horizontalRows[sourceY] = row
		}
		for x := 0; x < width; x++ {
			channels := [4]float64{}
			for _, yWeight := range vertical {
				pixel := horizontalRows[yWeight.index][x]
				channels[0] += pixel[0] * yWeight.weight
				channels[1] += pixel[1] * yWeight.weight
				channels[2] += pixel[2] * yWeight.weight
				channels[3] += pixel[3] * yWeight.weight
			}
			offset := dst.PixOffset(x, y)
			dst.Pix[offset] = clampImageChannel(channels[0])
			dst.Pix[offset+1] = clampImageChannel(channels[1])
			dst.Pix[offset+2] = clampImageChannel(channels[2])
			dst.Pix[offset+3] = clampImageChannel(channels[3])
		}
	}
	return dst
}

func clampImageChannel(value float64) uint8 {
	if value < 0 {
		return 0
	}
	if value > 255 {
		return 255
	}
	return uint8(value + 0.5)
}

func reduceForPillowLanczos(src image.Image, targetWidth, targetHeight int) image.Image {
	bounds := src.Bounds()
	sourceWidth, sourceHeight := bounds.Dx(), bounds.Dy()
	factor := func(sourceSize, targetSize int) int {
		ratio := float64(sourceSize) / float64(targetSize)
		if ratio <= 3 {
			return 1
		}
		return max(1, int(math.Floor(ratio/3)))
	}
	xFactor := factor(sourceWidth, targetWidth)
	yFactor := factor(sourceHeight, targetHeight)
	if xFactor == 1 && yFactor == 1 {
		return src
	}
	intermediateWidth := sourceWidth
	if xFactor > 1 {
		intermediateWidth = max(targetWidth, (sourceWidth+xFactor-1)/xFactor)
	}
	intermediateHeight := sourceHeight
	if yFactor > 1 {
		intermediateHeight = max(targetHeight, (sourceHeight+yFactor-1)/yFactor)
	}
	dst := image.NewNRGBA(image.Rect(0, 0, intermediateWidth, intermediateHeight))
	for y := 0; y < intermediateHeight; y++ {
		top := float64(y) * float64(sourceHeight) / float64(intermediateHeight)
		bottom := float64(y+1) * float64(sourceHeight) / float64(intermediateHeight)
		for x := 0; x < intermediateWidth; x++ {
			left := float64(x) * float64(sourceWidth) / float64(intermediateWidth)
			right := float64(x+1) * float64(sourceWidth) / float64(intermediateWidth)
			channels := [4]float64{}
			total := 0.0
			for sourceY := int(math.Floor(top)); sourceY < int(math.Ceil(bottom)); sourceY++ {
				yWeight := math.Min(bottom, float64(sourceY+1)) - math.Max(top, float64(sourceY))
				for sourceX := int(math.Floor(left)); sourceX < int(math.Ceil(right)); sourceX++ {
					xWeight := math.Min(right, float64(sourceX+1)) - math.Max(left, float64(sourceX))
					weight := xWeight * yWeight
					pixel := color.NRGBAModel.Convert(src.At(bounds.Min.X+sourceX, bounds.Min.Y+sourceY)).(color.NRGBA)
					channels[0] += float64(pixel.R) * weight
					channels[1] += float64(pixel.G) * weight
					channels[2] += float64(pixel.B) * weight
					channels[3] += float64(pixel.A) * weight
					total += weight
				}
			}
			destinationOffset := dst.PixOffset(x, y)
			if total == 0 {
				continue
			}
			for channel, value := range channels {
				dst.Pix[destinationOffset+channel] = uint8(value/total + 0.5)
			}
		}
	}
	return dst
}
