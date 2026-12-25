package chatgpt

import (
	"bytes"
	"errors"
	"image"
	"image/draw"
	_ "image/gif"
	_ "image/jpeg"
	"image/png"
	"math"
)

// maxCompositeDecodedBytes 限制图片与 mask 解码后预计占用的像素内存。
// 压缩图片的文件大小可能很小，但解码后的像素缓冲可能达到数百 MB。
const maxCompositeDecodedBytes = 256 << 20

// CompositeMaskPNG 将 mask 的 alpha/灰度通道合成到原图 alpha，输出 PNG。
// 对应 Python 图片编辑链路中 _composite_mask 的行为。
func CompositeMaskPNG(imageData, maskData []byte) ([]byte, error) {
	if len(imageData) == 0 || len(maskData) == 0 {
		return nil, errors.New("image or mask is empty")
	}
	source, _, err := image.Decode(bytes.NewReader(imageData))
	if err != nil {
		return nil, errors.New("图片输入无效")
	}
	mask, _, err := image.Decode(bytes.NewReader(maskData))
	if err != nil {
		return nil, errors.New("mask 图片无效")
	}
	bounds := source.Bounds()
	width, height := bounds.Dx(), bounds.Dy()
	if width <= 0 || height <= 0 {
		return nil, errors.New("图片尺寸无效")
	}
	maskBounds := mask.Bounds()
	maskWidth, maskHeight := maskBounds.Dx(), maskBounds.Dy()
	if maskWidth <= 0 || maskHeight <= 0 {
		return nil, errors.New("mask 尺寸无效")
	}
	decodedBytes := uint64(width)*uint64(height)*4 + uint64(maskWidth)*uint64(maskHeight)*4 + uint64(width)*uint64(height)*4
	if decodedBytes > maxCompositeDecodedBytes {
		return nil, errors.New("图片与 mask 解码后的像素内存超过限制")
	}
	output := image.NewNRGBA(image.Rect(0, 0, width, height))
	draw.Draw(output, output.Bounds(), source, bounds.Min, draw.Src)
	for y := 0; y < height; y++ {
		for x := 0; x < width; x++ {
			alpha := sampleMaskAlpha(mask, x, y, width, height)
			pixel := output.NRGBAAt(x, y)
			pixel.A = alpha
			output.SetNRGBA(x, y, pixel)
		}
	}
	var encoded bytes.Buffer
	if err := png.Encode(&encoded, output); err != nil {
		return nil, err
	}
	return encoded.Bytes(), nil
}

func maskChannel(img image.Image, x, y int) uint8 {
	switch current := img.(type) {
	case *image.Gray:
		return current.GrayAt(x, y).Y
	case *image.NRGBA:
		return current.NRGBAAt(x, y).A
	case *image.RGBA:
		return current.RGBAAt(x, y).A
	case *image.Paletted:
		pixel := current.Palette[current.ColorIndexAt(x, y)]
		if pixel != nil {
			r, g, b, a := pixel.RGBA()
			if a < 0xffff {
				return uint8(a >> 8)
			}
			luma := 0.299*float64(r>>8) + 0.587*float64(g>>8) + 0.114*float64(b>>8)
			return uint8(math.Round(luma))
		}
		return 0
	default:
		r, g, b, _ := current.At(x, y).RGBA()
		luma := 0.299*float64(r>>8) + 0.587*float64(g>>8) + 0.114*float64(b>>8)
		return uint8(math.Round(luma))
	}
}

func sampleMaskAlpha(mask image.Image, x, y, targetWidth, targetHeight int) uint8 {
	bounds := mask.Bounds()
	maskWidth, maskHeight := bounds.Dx(), bounds.Dy()
	if maskWidth == targetWidth && maskHeight == targetHeight {
		return maskChannel(mask, bounds.Min.X+x, bounds.Min.Y+y)
	}
	if maskWidth <= 1 || maskHeight <= 1 || targetWidth <= 1 || targetHeight <= 1 {
		sx := bounds.Min.X + min(maskWidth-1, x*maskWidth/max(1, targetWidth))
		sy := bounds.Min.Y + min(maskHeight-1, y*maskHeight/max(1, targetHeight))
		return maskChannel(mask, sx, sy)
	}
	fx := float64(x) * float64(maskWidth-1) / float64(targetWidth-1)
	fy := float64(y) * float64(maskHeight-1) / float64(targetHeight-1)
	x0 := int(math.Floor(fx))
	y0 := int(math.Floor(fy))
	x1 := min(x0+1, maskWidth-1)
	y1 := min(y0+1, maskHeight-1)
	dx := fx - float64(x0)
	dy := fy - float64(y0)
	top := float64(maskChannel(mask, bounds.Min.X+x0, bounds.Min.Y+y0))*(1-dx) + float64(maskChannel(mask, bounds.Min.X+x1, bounds.Min.Y+y0))*dx
	bottom := float64(maskChannel(mask, bounds.Min.X+x0, bounds.Min.Y+y1))*(1-dx) + float64(maskChannel(mask, bounds.Min.X+x1, bounds.Min.Y+y1))*dx
	value := top*(1-dy) + bottom*dy
	return uint8(math.Round(math.Max(0, math.Min(255, value))))
}
