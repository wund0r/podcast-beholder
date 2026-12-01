package main

import (
	"fmt"
	"image"
	"image/png"
	"math"
	"os"
)

// Sample actual pixels so the palette contains the artwork's accents, rather
// than blends introduced by resizing. Quantization keeps this deliberately small.
func coverPalette(path string) (image.Point, string, error) {
	f, err := os.Open(path)
	if err != nil {
		return image.Point{}, "", err
	}
	defer f.Close()
	img, err := png.Decode(f)
	if err != nil {
		return image.Point{}, "", fmt.Errorf("read video cover: %w", err)
	}
	return img.Bounds().Size(), chooseSpectrumColor(img), nil
}

type rgb struct{ r, g, b float64 }

func (c rgb) luminance() float64 {
	linear := func(v float64) float64 {
		if v <= .04045 {
			return v / 12.92
		}
		return math.Pow((v+.055)/1.055, 2.4)
	}
	return .2126*linear(c.r) + .7152*linear(c.g) + .0722*linear(c.b)
}

func (c rgb) hex() string {
	return fmt.Sprintf("#%02x%02x%02x", int(math.Round(c.r*255)), int(math.Round(c.g*255)), int(math.Round(c.b*255)))
}

func chooseSpectrumColor(img image.Image) string {
	type bucket struct {
		sum   rgb
		count int
	}
	var buckets [512]bucket
	var top []float64
	bounds := img.Bounds()
	w, h := min(192, bounds.Dx()), min(108, bounds.Dy())
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			r, g, b, _ := img.At(bounds.Min.X+(2*x+1)*bounds.Dx()/(2*w), bounds.Min.Y+(2*y+1)*bounds.Dy()/(2*h)).RGBA()
			// RGBA is premultiplied; count transparent pixels as black here.
			c := rgb{float64(r) / 65535, float64(g) / 65535, float64(b) / 65535}
			index := min(7, int(c.r*8))*64 + min(7, int(c.g*8))*8 + min(7, int(c.b*8))
			group := &buckets[index]
			group.sum.r += c.r
			group.sum.g += c.g
			group.sum.b += c.b
			group.count++
			if y < max(1, h*160/1080) {
				top = append(top, c.luminance())
			}
		}
	}
	visibility := func(c rgb) float64 {
		lum, visible := c.luminance(), 0
		for _, bg := range top {
			if (max(lum, bg)+.05)/(min(lum, bg)+.05) >= 3 {
				visible++
			}
		}
		return float64(visible) / float64(len(top))
	}
	best, score := "", 0.0
	for _, group := range buckets {
		population := float64(group.count) / float64(w*h)
		if population < .002 {
			continue
		}
		n := float64(group.count)
		c := rgb{group.sum.r / n, group.sum.g / n, group.sum.b / n}
		value := max(c.r, c.g, c.b)
		saturation := 0.0
		if value > 0 {
			saturation = (value - min(c.r, c.g, c.b)) / value
		}
		visible := visibility(c)
		if saturation < .12 || c.luminance() < .025 || visible < .8 {
			continue
		}
		s := math.Sqrt(population) * visible * (1 - .5*math.Abs(saturation-.5))
		if s > score {
			best, score = c.hex(), s
		}
	}
	if best == "" {
		light, dark := rgb{.95, .95, .95}, rgb{.08, .08, .08}
		best = light.hex()
		if visibility(dark) > visibility(light) {
			best = dark.hex()
		}
	}
	return best
}
