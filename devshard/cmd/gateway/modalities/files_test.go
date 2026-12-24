package modalities

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"hash/crc32"
	"image"
	"image/color"
	"image/gif"
	"image/jpeg"
	"image/png"
	"strings"
	"testing"
)

const (
	webpLossyBase64    = "UklGRlQAAABXRUJQVlA4IEgAAADQAwCdASosAQIAP83m8HK/uDMsIagD8DmJaQDKeAYaqTAWpBfetGgA/tDKhdo/kdhDdhffRYkjqAJshI1oRMaKNOfV/+V8sAA="
	webpLosslessBase64 = "UklGRh4AAABXRUJQVlA4TBEAAAAvK0EAAAdQjyLXo/+BiOh/AAA="
	webpExtendedBase64 = "UklGRngAAABXRUJQVlA4WAoAAAAQAAAAKwEAAQAAQUxQSAoAAAABB1CtiAhERP8DVlA4IEgAAADQAwCdASosAQIAP83m8HK/uDMsIagD8DmJaQDKeAYaqTAWpBfetGgA/tDKhdo/kdhDdhffRYkjqAJshI1oRMaKNOfV/+V8sAA="
	webpSampleWidth    = 300
	webpSampleHeight   = 2

	pngWidthOffset    = 16
	pngHeightOffset   = 20
	pngHeaderChunk    = 12
	pngHeaderChecksum = 29
)

func testPicture(width, height int) image.Image {
	return image.NewPaletted(image.Rect(0, 0, width, height), color.Palette{color.White, color.Black})
}

func pngFile(t *testing.T, width, height int) string {
	t.Helper()
	var file bytes.Buffer
	if err := png.Encode(&file, testPicture(width, height)); err != nil {
		t.Fatalf("png.Encode(): %v", err)
	}
	return file.String()
}

func pngClaiming(t *testing.T, width, height uint32) string {
	t.Helper()
	file := []byte(pngFile(t, 1, 1))
	binary.BigEndian.PutUint32(file[pngWidthOffset:], width)
	binary.BigEndian.PutUint32(file[pngHeightOffset:], height)
	binary.BigEndian.PutUint32(file[pngHeaderChecksum:], crc32.ChecksumIEEE(file[pngHeaderChunk:pngHeaderChecksum]))
	return string(file)
}

func pngChunk(kind, content string) string {
	chunk := string(binary.BigEndian.AppendUint32(nil, uint32(len(content)))) + kind + content
	return string(binary.BigEndian.AppendUint32([]byte(chunk), crc32.ChecksumIEEE([]byte(kind+content))))
}

func pngWithout(t *testing.T, kind string) string {
	t.Helper()
	file := pngFile(t, 16, 16)
	start := strings.Index(file, kind) - 4
	length := int(binary.BigEndian.Uint32([]byte(file[start:])))
	return file[:start] + file[start+12+length:]
}

func pngWithSecondHeader(t *testing.T) string {
	t.Helper()
	file := pngFile(t, 16, 16)
	return file[:33] + pngChunk("IHDR", "\x00\x00\xea\x60\x00\x00\xea\x60\x08\x02\x00\x00\x00") + file[33:]
}

func pngWithMetadata(t *testing.T) string {
	t.Helper()
	file := pngFile(t, 64, 64)
	return file[:33] + pngChunk("tEXt", "Comment\x00"+strings.Repeat("m", 1<<20)) + file[33:]
}

func jpegFile(t *testing.T, width, height int) string {
	t.Helper()
	var file bytes.Buffer
	if err := jpeg.Encode(&file, testPicture(width, height), nil); err != nil {
		t.Fatalf("jpeg.Encode(): %v", err)
	}
	return file.String()
}

func jpegWithThumbnail(t *testing.T) string {
	t.Helper()
	thumbnail, photo := jpegFile(t, 8, 8), jpegFile(t, 64, 64)
	segment := binary.BigEndian.AppendUint16([]byte("\xff\xe1"), uint16(len(thumbnail)+2))
	return photo[:2] + string(segment) + thumbnail + photo[2:]
}

func jpegWithSecondFrame(t *testing.T) string {
	t.Helper()
	photo := jpegFile(t, 16, 16)
	return photo[:2] + "\xff\xc0\x00\x0b\x08\xfd\xe8\xfd\xe8\x01\x01\x11\x00" + photo[2:]
}

func jpegWithHeader(t *testing.T, header string) string {
	t.Helper()
	photo := jpegFile(t, 16, 16)
	return photo[:2] + header + photo[2:]
}

func jpegHidingFrame(marker, segment string) string {
	return "\xff\xd8\xff\xe0\x00\x10\x4a\x46\x49\x46\x00\x01\x01\x00\x00\x01\x00\x01\x00\x00" +
		"\xff\xc0\x00\x0b\x08\x00\x40\x00\x40\x01\x01\x11\x00" +
		"\xff" + marker + segment +
		"\xff\xda\x00\x08\x01\x01\x00\x00\x3f\x00\x00\x00\xff\xd9"
}

func gifClaimingFrame(t *testing.T, width, height uint16) string {
	t.Helper()
	file := []byte(gifFile(t))
	frame := bytes.Index(file, []byte("\x2c\x00\x00\x00\x00\x10\x00\x10\x00"))
	if frame < 0 {
		t.Fatal("the GIF sample has no 16x16 frame")
	}
	binary.LittleEndian.PutUint16(file[frame+5:], width)
	binary.LittleEndian.PutUint16(file[frame+7:], height)
	return string(file)
}

func gifFile(t *testing.T) string {
	t.Helper()
	var file bytes.Buffer
	if err := gif.Encode(&file, testPicture(16, 16), nil); err != nil {
		t.Fatalf("gif.Encode(): %v", err)
	}
	return file.String()
}

func webpFile(t *testing.T, encoded string) string {
	t.Helper()
	file, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		t.Fatalf("decoding the WebP sample: %v", err)
	}
	return string(file)
}

func webpWithFrame(kind, frame string) string {
	chunk := "WEBP" + kind + string(binary.LittleEndian.AppendUint32(nil, uint32(len(frame)))) + frame
	return "RIFF" + string(binary.LittleEndian.AppendUint32(nil, uint32(len(chunk)))) + chunk
}

func webpLosslessClaiming(width, height uint32) string {
	sides := (width - 1) | (height-1)<<14
	return webpWithFrame("VP8L", "\x2f"+string(binary.LittleEndian.AppendUint32(nil, sides))+strings.Repeat("\x00", 9))
}

func mp4Box(kind, content string) string {
	return string(binary.BigEndian.AppendUint32(nil, uint32(len(content)+8))) + kind + content
}

func mp4LargeBox(kind, content string) string {
	header := append(binary.BigEndian.AppendUint32(nil, 1), kind...)
	return string(binary.BigEndian.AppendUint64(header, uint64(len(content)+16))) + content
}

func mp4Movie() string {
	return mp4Box("moov", mp4Box("trak", mp4Box("mdia", mp4Box("hdlr", strings.Repeat("\x00", 8)+"vide"))))
}

func mp4File() string {
	return mp4Box("ftyp", "isom\x00\x00\x02\x00isommp41") + mp4Movie() + mp4Box("mdat", strings.Repeat("d", 256))
}

func webmFile() string {
	return "\x1a\x45\xdf\xa3\x84webm" + "\x18\x53\x80\x67" + "\x16\x54\xae\x6b" + "tracks" + "\x1f\x43\xb6\x75" + "frames"
}

// Test flow:
//  1. Check whole files of every supported format: each WebP layout, a photo with a thumbnail, one with a clip after it, a PNG with a megabyte of metadata before its palette, a GIF padded after its end, an MP4 with a 64-bit box and one whose last box runs to the end.
//  2. Assert each is accepted.
func TestWholeMediaFilesAreAccepted(t *testing.T) {
	images := map[string]string{
		"png":                pngFile(t, 16, 16),
		"png with a tail":    pngFile(t, 16, 16) + "appended by an editor",
		"jpeg":               jpegFile(t, 16, 16),
		"jpeg and thumbnail": jpegWithThumbnail(t),
		"jpeg with a tail":   jpegFile(t, 16, 16) + "a phone's motion clip \xff\xda",
		"png and metadata":   pngWithMetadata(t),
		"gif":                gifFile(t),
		"gif padded":         gifFile(t) + "\x00\x00",
		"webp lossy":         webpFile(t, webpLossyBase64),
		"webp lossless":      webpFile(t, webpLosslessBase64),
		"webp extended":      webpFile(t, webpExtendedBase64),
		"longest side ratio": pngFile(t, 200, 1),
	}
	for name, file := range images {
		if _, err := checkImageFile([]byte(file)); err != nil {
			t.Errorf("%s: checkImageFile() = %v, want nil", name, err)
		}
	}
	videos := map[string]string{
		"mp4":               mp4File(),
		"mp4 with 64 bits":  mp4Box("ftyp", "isom") + mp4LargeBox("mdat", "data") + mp4Movie(),
		"mp4 open last box": mp4Box("ftyp", "isom") + mp4Movie() + "\x00\x00\x00\x00mdatdata",
		"webm":              webmFile(),
	}
	for name, file := range videos {
		if _, err := checkVideoFile([]byte(file)); err != nil {
			t.Errorf("%s: checkVideoFile() = %v, want nil", name, err)
		}
	}
}

// Test flow:
//  1. Check JPEGs with each segment an ordinary file carries before its scan: a progressive frame, EXIF, XMP, ICC, Photoshop, a comment, a restart interval and fill bytes.
//  2. Assert each is accepted.
//  3. Check a 64 by 64 JPEG with an 18000 by 18000 frame inside a segment Pillow does not skip by its length, and ones with a marker Pillow does not know or the standard ends the picture at.
//  4. Assert each is refused.
func TestOnlyJPEGMarkersPillowReadsAlikeAreAccepted(t *testing.T) {
	for name, file := range map[string]string{
		"progressive":      strings.Replace(jpegFile(t, 16, 16), "\xff\xc0", "\xff\xc2", 1),
		"exif":             jpegWithHeader(t, "\xff\xe1\x00\x08Exif\x00\x00"),
		"xmp":              jpegWithHeader(t, "\xff\xe1\x00\x1fhttp://ns.adobe.com/xap/1.0/\x00"),
		"icc":              jpegWithHeader(t, "\xff\xe2\x00\x10ICC_PROFILE\x00\x01\x01"),
		"photoshop":        jpegWithHeader(t, "\xff\xed\x00\x10Photoshop 3.0\x00"),
		"comment":          jpegWithHeader(t, "\xff\xfe\x00\x07hello"),
		"restart interval": jpegWithHeader(t, "\xff\xdd\x00\x04\x00\x01"),
		"fill bytes":       jpegWithHeader(t, "\xff\xff\xff"),
	} {
		if _, err := checkImageFile([]byte(file)); err != nil {
			t.Errorf("%s: checkImageFile() = %v, want nil", name, err)
		}
	}

	const (
		hiddenFrame  = "\x00\x0f\xff\xc0\x00\x0b\x08\x46\x50\x46\x50\x01\x01\x11\x00"
		hiddenHeader = "\x00\x0b\x08\x46\x50\x46\x50\x01\x01\x11\x00"
	)
	for name, file := range map[string]string{
		"extension C8":    jpegHidingFrame("\xc8", hiddenFrame),
		"extension F0":    jpegHidingFrame("\xf0", hiddenFrame),
		"extension FD":    jpegHidingFrame("\xfd", hiddenFrame),
		"hierarchical DE": jpegHidingFrame("\xde", hiddenHeader),
		"reserved 02":     jpegHidingFrame("\x02", hiddenFrame),
		"temporary 01":    jpegHidingFrame("\x01", ""),
		"end of image D9": jpegHidingFrame("\xd9", ""),
	} {
		if _, err := checkImageFile([]byte(file)); err == nil {
			t.Errorf("%s: checkImageFile() = nil, want a refusal", name)
		}
	}
}

// Test flow:
//  1. Check files that only start like a supported one, are cut short, or claim a size no host opens.
//  2. Assert each is refused: a host answers such a file with an error, after the request has cost a nonce.
func TestFilesAHostCannotOpenAreRefused(t *testing.T) {
	photo, thumbnailed := jpegFile(t, 64, 64), jpegWithThumbnail(t)
	images := map[string]string{
		"nothing":                      "",
		"png signature alone":          pngSignature,
		"png cut short":                pngFile(t, 64, 64)[:60],
		"jpeg signature alone":         jpegSignature,
		"jpeg cut short":               photo[:len(photo)-20],
		"jpeg cut after its thumbnail": thumbnailed[:len(thumbnailed)-20],
		"gif cut short":                gifFile(t)[:20],
		"webp signature alone":         "RIFF\x04\x00\x00\x00WEBP",
		"webp cut short":               webpFile(t, webpLossyBase64)[:60],
		"webp unknown layout":          strings.Replace(webpFile(t, webpLossyBase64), "VP8 ", "VP9 ", 1),
		"webp lossy garbage":           webpWithFrame("VP8 ", strings.Repeat("g", 10)),
		"webp lossless garbage":        webpWithFrame("VP8L", strings.Repeat("g", 10)),
		"webp canvas without a frame":  webpFile(t, webpExtendedBase64)[:30],
		"png without pixels":           pngWithout(t, "IDAT"),
		"png with a second header":     pngWithSecondHeader(t),
		"png with a broken checksum":   strings.Replace(pngFile(t, 16, 16), "PLTE", "PLTF", 1),
		"jpeg with a second frame":     jpegWithSecondFrame(t),
		"gif frame past its screen":    gifClaimingFrame(t, 65_535, 65_535),
		"gif without a frame":          gifFile(t)[:13] + ";",
		"tiff":                         "II*\x00",
		"more pixels than hosts":       pngClaiming(t, 13_378, 13_378),
		"wider than hosts resize":      pngFile(t, 201, 1),
	}
	for name, file := range images {
		if _, err := checkImageFile([]byte(file)); err == nil {
			t.Errorf("%s: checkImageFile() = nil, want a refusal", name)
		}
	}
	videos := map[string]string{
		"nothing":              "",
		"mp4 signature alone":  "\x00\x00\x00\x18ftypisom",
		"mp4 without a movie":  mp4Box("ftyp", "isom") + mp4Box("mdat", "data"),
		"mp4 cut short":        mp4File()[:200],
		"mp4 movie of nothing": mp4Box("ftyp", "isom") + mp4Box("moov", ""),
		"mp4 of sound alone":   strings.Replace(mp4File(), "vide", "soun", 1),
		"webm without frames":  "\x1a\x45\xdf\xa3\x84webm" + "\x18\x53\x80\x67",
		"heic picture":         mp4Box("ftyp", "heic") + mp4Box("meta", "picture") + mp4Box("mdat", "data"),
		"mp4 box of no length": mp4Box("ftyp", "isom") + mp4Movie() + "\x00\x00\x00\x02mdat",
		"mp4 box past the end": mp4Box("ftyp", "isom") + mp4Movie() + "\x00\x00\x00\x01mdat\xff\xff\xff\xff\xff\xff\xff\xff",
		"webm signature alone": webmSignature,
	}
	for name, file := range videos {
		if _, err := checkVideoFile([]byte(file)); err == nil {
			t.Errorf("%s: checkVideoFile() = nil, want a refusal", name)
		}
	}
}

// Test flow:
//  1. Read the size of a 300 by 2 picture from each of the three WebP layouts.
//  2. Assert each reads as 300 by 2.
func TestWebPSizeIsReadFromEveryLayout(t *testing.T) {
	for name, encoded := range map[string]string{"lossy": webpLossyBase64, "lossless": webpLosslessBase64, "extended": webpExtendedBase64} {
		size, err := readWebPSize([]byte(webpFile(t, encoded)))
		if err != nil || size.Width != webpSampleWidth || size.Height != webpSampleHeight {
			t.Errorf("%s: readWebPSize() = %dx%d, %v; want %dx%d", name, size.Width, size.Height, err, webpSampleWidth, webpSampleHeight)
		}
	}
}

// Test flow:
//  1. Check pictures that claim far more pixels than their bytes can describe, and a blank page a scanner would write.
//  2. Assert only the page passes: a host is paid by the request's bytes, and a few bytes would buy hundreds of megabytes of decoding.
func TestAPictureMustWeighWhatItsPixelsCost(t *testing.T) {
	for name, testCase := range map[string]struct {
		file     string
		accepted bool
	}{
		"a screenful in a few bytes": {pngClaiming(t, 1920, 1080), false},
		"the largest webp":           {webpLosslessClaiming(16_384, 10_922), false},
		"a blank page":               {pngFile(t, 1240, 1754) + strings.Repeat("\x00", 3000), true},
	} {
		if _, err := checkImageFile([]byte(testCase.file)); (err == nil) != testCase.accepted {
			t.Errorf("%s: checkImageFile() = %v, want accepted %t", name, err, testCase.accepted)
		}
	}
}
