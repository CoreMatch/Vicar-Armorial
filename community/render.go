package community

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/color"
	"image/gif"
	"image/png"
	"math"
	"sort"
)

const width, height = 128, 144

type vector struct{ x, y, z float64 }
type face struct {
	points          [3]vector
	normal          vector
	u, v, w, h      float64
	mirror, overlay bool
	texture         image.Image
	scale           float64
}

func cuboid(x, y, z, w, h, d, u, v, grow float64, mirror, overlay bool) []face {
	l, r, bottom, top, back, front := x-grow, x+w+grow, y-grow, y+h+grow, z-grow, z+d+grow
	ltf, rtf := vector{l, top, front}, vector{r, top, front}
	lbf, rbf := vector{l, bottom, front}, vector{r, bottom, front}
	ltb, rtb := vector{l, top, back}, vector{r, top, back}
	lbb, rbb := vector{l, bottom, back}, vector{r, bottom, back}
	sideL, sideR := u, u+d+w
	if mirror {
		sideL, sideR = sideR, sideL
	}
	f := func(a, b, c, normal vector, u, v, w, h float64) face {
		return face{points: [3]vector{a, b, c}, normal: normal, u: u, v: v, w: w, h: h, mirror: mirror, overlay: overlay}
	}
	return []face{
		f(ltf, rtf, lbf, vector{z: 1}, u+d, v+d, w, h),
		f(rtb, ltb, rbb, vector{z: -1}, u+2*d+w, v+d, w, h),
		f(ltb, ltf, lbb, vector{x: -1}, sideL, v+d, d, h),
		f(rtf, rtb, rbf, vector{x: 1}, sideR, v+d, d, h),
		f(ltb, rtb, ltf, vector{y: 1}, u+d, v, w, d),
		f(lbf, rbf, lbb, vector{y: -1}, u+d+w, v, w, d),
	}
}

func slimSkin(skin image.Image, model string) bool {
	w, h := skin.Bounds().Dx(), skin.Bounds().Dy()
	if h != w {
		return false
	}
	if model == "slim" {
		return true
	}
	scale := w / 64
	black, white := true, true
	for _, area := range [][3]int{{50, 16, 4}, {54, 20, 12}, {42, 48, 4}, {46, 52, 12}} {
		for y := area[1] * scale; y < (area[1]+area[2])*scale; y++ {
			for x := area[0] * scale; x < (area[0]+2)*scale; x++ {
				c := color.NRGBAModel.Convert(skin.At(x, y)).(color.NRGBA)
				if c.A == 0 {
					return true
				}
				black = black && c == (color.NRGBA{A: 255})
				white = white && c == (color.NRGBA{R: 255, G: 255, B: 255, A: 255})
			}
		}
	}
	return model == "auto" && (black || white)
}

func skinFaces(slim, legacy bool) []face {
	arm := 4.0
	if slim {
		arm = 3
	}
	armU, armV, legU, legV := 32.0, 48.0, 16.0, 48.0
	if legacy {
		armU, armV, legU, legV = 40, 16, 0, 16
	}
	faces := cuboid(-4, 24, -4, 8, 8, 8, 0, 0, 0, false, false)
	faces = append(faces, cuboid(-4, 12, -2, 8, 12, 4, 16, 16, 0, false, false)...)
	faces = append(faces, cuboid(-4-arm, 12, -2, arm, 12, 4, 40, 16, 0, false, false)...)
	faces = append(faces, cuboid(4, 12, -2, arm, 12, 4, armU, armV, 0, legacy, false)...)
	faces = append(faces, cuboid(-4, 0, -2, 4, 12, 4, 0, 16, 0, false, false)...)
	faces = append(faces, cuboid(0, 0, -2, 4, 12, 4, legU, legV, 0, legacy, false)...)
	faces = append(faces, cuboid(-4, 24, -4, 8, 8, 8, 32, 0, .5, false, true)...)
	if !legacy {
		faces = append(faces, cuboid(-4, 12, -2, 8, 12, 4, 16, 32, .25, false, true)...)
		faces = append(faces, cuboid(-4-arm, 12, -2, arm, 12, 4, 40, 32, .25, false, true)...)
		faces = append(faces, cuboid(4, 12, -2, arm, 12, 4, 48, 48, .25, false, true)...)
		faces = append(faces, cuboid(-4, 0, -2, 4, 12, 4, 0, 32, .25, false, true)...)
		faces = append(faces, cuboid(0, 0, -2, 4, 12, 4, 0, 48, .25, false, true)...)
	}
	return faces
}

func capeFaces(data []byte) []face {
	header, err := png.DecodeConfig(bytes.NewReader(data))
	if err != nil || header.Width > 2048 || header.Height > 2048 {
		return nil
	}
	texture, err := png.Decode(bytes.NewReader(data))
	if err != nil {
		return nil
	}
	w, h := header.Width, header.Height
	faces := cuboid(-5, -16, 0, 10, 16, 1, 0, 0, 0, false, true)
	var scale float64
	for _, atlas := range [][2]int{{64, 32}, {22, 17}, {46, 22}} {
		if w*atlas[1] == h*atlas[0] {
			scale = float64(w) / float64(atlas[0])
			break
		}
	}
	if scale == 0 {
		scale = 1
		faces = faces[:2]
		for i := range faces {
			faces[i].u, faces[i].v, faces[i].w, faces[i].h = 0, 0, float64(w), float64(h)
		}
	}
	sin, cos := math.Sincos(math.Pi / 18)
	rotate := func(p vector) vector { return vector{-p.x, p.y*cos + p.z*sin, p.y*sin - p.z*cos} }
	for i := range faces {
		f := &faces[i]
		f.texture, f.scale, f.normal = texture, scale, rotate(f.normal)
		for j, p := range f.points {
			p = rotate(p)
			p.y += 24
			p.z -= 2.25
			f.points[j] = p
		}
	}
	return faces
}

func paint(frame *image.NRGBA, depth []float64, f face, texture image.Image, scale float64, project func(vector) vector, light float64) {
	a, b, c := project(f.points[0]), project(f.points[1]), project(f.points[2])
	ax, ay := b.x-a.x, b.y-a.y
	bx, by := c.x-a.x, c.y-a.y
	det := ax*by - ay*bx
	if math.Abs(det) < .0001 {
		return
	}
	left := max(0, int(math.Floor(min(a.x, b.x, c.x, c.x+ax))))
	right := min(width, int(math.Ceil(max(a.x, b.x, c.x, c.x+ax))))
	top := max(0, int(math.Floor(min(a.y, b.y, c.y, c.y+ay))))
	bottom := min(height, int(math.Ceil(max(a.y, b.y, c.y, c.y+ay))))
	for y := top; y < bottom; y++ {
		for x := left; x < right; x++ {
			dx, dy := float64(x)+.5-a.x, float64(y)+.5-a.y
			u, v := (by*dx-bx*dy)/det, (ax*dy-ay*dx)/det
			if u < 0 || u >= 1 || v < 0 || v >= 1 {
				continue
			}
			z := a.z + u*(b.z-a.z) + v*(c.z-a.z)
			index := y*width + x
			if z <= depth[index] {
				continue
			}
			sx := int(math.Floor((f.u + u*f.w) * scale))
			if f.mirror {
				sx = int(math.Ceil((f.u+(1-u)*f.w)*scale)) - 1
			}
			sy := int(math.Floor((f.v + v*f.h) * scale))
			src := color.NRGBAModel.Convert(texture.At(sx, sy)).(color.NRGBA)
			alpha := 1.0
			if f.overlay {
				alpha = float64(src.A) / 255
			}
			if alpha == 0 {
				continue
			}
			for i, value := range []uint8{src.R, src.G, src.B} {
				j := index*4 + i
				frame.Pix[j] = uint8(math.Round(float64(value)*light*alpha + float64(frame.Pix[j])*(1-alpha)))
			}
			depth[index] = z
		}
	}
}

type frequency struct {
	rgb   uint32
	count int
}

func paletted(frame *image.NRGBA) *image.Paletted {
	counts := make(map[uint32]int)
	pixel := func(i int) uint32 {
		return uint32(frame.Pix[i])<<16 | uint32(frame.Pix[i+1])<<8 | uint32(frame.Pix[i+2])
	}
	for i := 0; i < len(frame.Pix); i += 4 {
		counts[pixel(i)]++
	}
	frequencies := make([]frequency, 0, len(counts))
	for rgb, count := range counts {
		frequencies = append(frequencies, frequency{rgb, count})
	}
	sort.Slice(frequencies, func(i, j int) bool {
		if frequencies[i].count == frequencies[j].count {
			return frequencies[i].rgb < frequencies[j].rgb
		}
		return frequencies[i].count > frequencies[j].count
	})
	asColor := func(rgb uint32) color.NRGBA { return color.NRGBA{uint8(rgb >> 16), uint8(rgb >> 8), uint8(rgb), 255} }
	palette := make(color.Palette, 0, min(len(frequencies), 256))
	indexes := make(map[uint32]uint8, len(frequencies))
	for _, entry := range frequencies[:cap(palette)] {
		indexes[entry.rgb] = uint8(len(palette))
		palette = append(palette, asColor(entry.rgb))
	}
	for _, entry := range frequencies[len(palette):] {
		indexes[entry.rgb] = uint8(palette.Index(asColor(entry.rgb)))
	}
	result := image.NewPaletted(frame.Rect, palette)
	for i := range result.Pix {
		result.Pix[i] = indexes[pixel(i*4)]
	}
	return result
}

func render(ctx context.Context, skinBytes []byte, model string, cape []byte) ([]byte, error) {
	header, err := png.DecodeConfig(bytes.NewReader(skinBytes))
	w, h := header.Width, header.Height
	if err != nil || w < 64 || w > 512 || w%64 != 0 || (h != w && h*2 != w) {
		return nil, errors.New("unsupported skin size")
	}
	skin, err := png.Decode(bytes.NewReader(skinBytes))
	if err != nil {
		return nil, err
	}
	faces := append(skinFaces(slimSkin(skin, model), h != w), capeFaces(cape)...)
	output := gif.GIF{LoopCount: 0}
	sinTilt, cosTilt := math.Sincos(.14)
	for index := range 32 {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		sin, cos := math.Sincos(2 * math.Pi * float64(index) / 32)
		view := vector{sin * cosTilt, sinTilt, cos * cosTilt}
		project := func(p vector) vector {
			side, forward, up := p.x*cos-p.z*sin, p.x*sin+p.z*cos, p.y-16
			return vector{width/2 + 3.85*side, height/2 - 3.85*(up*cosTilt-forward*sinTilt), up*sinTilt + forward*cosTilt}
		}
		frame := image.NewNRGBA(image.Rect(0, 0, width, height))
		depth := make([]float64, width*height)
		for i := range depth {
			depth[i] = math.Inf(-1)
			copy(frame.Pix[i*4:i*4+4], []byte{29, 39, 54, 255})
		}
		for _, face := range faces {
			normal := face.normal
			if normal.x*view.x+normal.y*view.y+normal.z*view.z <= 1e-5 {
				continue
			}
			light := 1.0
			if math.Abs(normal.y) <= .9 {
				light = .82 + .14*math.Abs(normal.x*view.x+normal.z*view.z)
			}
			texture, scale := skin, float64(w)/64
			if face.texture != nil {
				texture, scale = face.texture, face.scale
			}
			paint(frame, depth, face, texture, scale, project, light)
		}
		output.Image = append(output.Image, paletted(frame))
		output.Delay = append(output.Delay, 16)
	}
	var dst bytes.Buffer
	err = gif.EncodeAll(&dst, &output)
	return dst.Bytes(), err
}
