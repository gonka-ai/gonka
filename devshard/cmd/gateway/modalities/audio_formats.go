package modalities

import (
	"encoding/binary"
	"fmt"
)

// The bytes that open and frame a file of each audio format, and the fields a decoder needs. See README.md, "Files".
const (
	wavSignature         = "WAVE"
	wavFormat            = "fmt "
	wavFormatBytes       = 16
	wavChannelsOffset    = 2
	wavSampleRateOffset  = 4
	wavBlockAlignOffset  = 12
	wavSampleBitsOffset  = 14
	wavSubformatOffset   = 24
	wavSubformatTag      = 2
	wavSubformatTail     = "\x00\x00\x00\x00\x10\x00\x80\x00\x00\xaa\x00\x38\x9b\x71"
	wavPCM               = 0x0001
	wavMSADPCM           = 0x0002
	wavFloat             = 0x0003
	wavALaw              = 0x0006
	wavMuLaw             = 0x0007
	wavIMAADPCM          = 0x0011
	wavGSM               = 0x0031
	wavMP3               = 0x0055
	wavExtensible        = 0xfffe
	wavPackedBits        = 24
	wavPackedBytes       = 4
	wavSamples           = "data"
	wavUnknownLength     = 0xffffffff
	wavLowestSampleRate  = 8_000
	wavHighestSampleRate = 192_000

	mp3TagSignature    = "ID3"
	mp3TagHeader       = 10
	mp3TagFlagsOffset  = 5
	mp3TagHasFooter    = 0x10
	mp3TagSizeOffset   = 6
	mp3TagSizeBits     = 7
	mp3FrameHeader     = 4
	mp3SyncShift       = 21
	mp3Sync            = 0x7ff
	mp3VersionShift    = 19
	mp3VersionMask     = 0x3
	mp3Version25       = 0
	mp3Version2        = 2
	mp3Version1        = 3
	mp3LayerShift      = 17
	mp3LayerMask       = 0x3
	mp3LayerIII        = 1
	mp3BitrateShift    = 12
	mp3BitrateMask     = 0xf
	mp3SampleRateShift = 10
	mp3SampleRateMask  = 0x3
	mp3PaddingShift    = 9
	mp3PaddingMask     = 0x1

	bitsPerByte     = 8
	bitsPerKilobit  = 1000
	mp3FrameSamples = 1152
	mp3HalfFrame    = mp3FrameSamples / 2
)

type wavSampleBits struct{ multipleOf, most int }

type mp3Version struct {
	frameSamples int
	kilobits     [mp3BitrateMask + 1]int
	sampleRates  [mp3SampleRateMask + 1]int
}

var (
	audioFormats = map[string]func(file []byte) error{audioFormatWAV: checkWAV, audioFormatMP3: checkMP3}

	wavEncodings = map[uint16]wavSampleBits{
		wavPCM: {1, 32}, wavFloat: {32, 64}, wavALaw: {8, 8}, wavMuLaw: {8, 8},
		wavMSADPCM: {}, wavIMAADPCM: {}, wavGSM: {}, wavMP3: {},
	}

	mp3LowKilobits = [mp3BitrateMask + 1]int{0, 8, 16, 24, 32, 40, 48, 56, 64, 80, 96, 112, 128, 144, 160}
	mp3Versions    = map[uint32]mp3Version{
		mp3Version1:  {mp3FrameSamples, [mp3BitrateMask + 1]int{0, 32, 40, 48, 56, 64, 80, 96, 112, 128, 160, 192, 224, 256, 320}, [mp3SampleRateMask + 1]int{44_100, 48_000, 32_000}},
		mp3Version2:  {mp3HalfFrame, mp3LowKilobits, [mp3SampleRateMask + 1]int{22_050, 24_000, 16_000}},
		mp3Version25: {mp3HalfFrame, mp3LowKilobits, [mp3SampleRateMask + 1]int{11_025, 12_000, 8_000}},
	}
)

func checkWAV(file []byte) error {
	if !hasAt(file, 0, riffSignature) || !hasAt(file, riffFormOffset, wavSignature) {
		return errUnsupportedFile
	}
	hasFormat := false
	for chunks := file[riffChunksOffset:]; len(chunks) >= riffChunkHeader; {
		length, content := binary.LittleEndian.Uint32(chunks[riffSizeOffset:]), chunks[riffChunkHeader:]
		if hasAt(chunks, 0, wavSamples) && length == wavUnknownLength {
			length = uint32(len(content))
		}
		if uint64(length) > uint64(len(content)) {
			return errBrokenFile
		}
		switch {
		case hasAt(chunks, 0, wavSamples):
			if !hasFormat || length == 0 {
				return errBrokenFile
			}
			return nil
		case hasAt(chunks, 0, wavFormat):
			if err := checkWAVFormat(content[:length]); err != nil {
				return err
			}
			hasFormat = true
		}
		chunks = skip(content, int(length)+int(length)%riffChunkAlignment)
	}
	return errBrokenFile
}

func checkWAVFormat(format []byte) error {
	if len(format) < wavFormatBytes {
		return errBrokenFile
	}
	channels := int(binary.LittleEndian.Uint16(format[wavChannelsOffset:]))
	if channels == 0 {
		return errBrokenFile
	}
	rate := binary.LittleEndian.Uint32(format[wavSampleRateOffset:])
	if rate < wavLowestSampleRate || rate > wavHighestSampleRate {
		return fmt.Errorf("has %d samples a second; send between %d and %d", rate, wavLowestSampleRate, wavHighestSampleRate)
	}
	encoding := wavEncoding(format)
	allowed, isKnown := wavEncodings[encoding]
	if !isKnown {
		return fmt.Errorf("has WAV encoding 0x%04x; send PCM, float, A-law, mu-law, ADPCM, GSM or MP3", encoding)
	}
	if isCompressed := allowed == (wavSampleBits{}); isCompressed {
		return nil
	}
	bits, blockAlign := int(binary.LittleEndian.Uint16(format[wavSampleBitsOffset:])), int(binary.LittleEndian.Uint16(format[wavBlockAlignOffset:]))
	if bits == 0 || bits > allowed.most || bits%allowed.multipleOf != 0 {
		return errBrokenFile
	}
	isPacked := encoding == wavPCM && bits == wavPackedBits && blockAlign == channels*wavPackedBytes
	if wholeBytes := (bits + bitsPerByte - 1) / bitsPerByte; blockAlign != channels*wholeBytes && !isPacked {
		return errBrokenFile
	}
	return nil
}

func wavEncoding(format []byte) uint16 {
	encoding := binary.LittleEndian.Uint16(format)
	if encoding == wavExtensible && hasAt(format, wavSubformatOffset+wavSubformatTag, wavSubformatTail) {
		return binary.LittleEndian.Uint16(format[wavSubformatOffset:])
	}
	return encoding
}

func checkMP3(file []byte) error {
	isTagged := hasAt(file, 0, mp3TagSignature)
	if isTagged {
		if len(file) < mp3TagHeader {
			return errBrokenFile
		}
		file = skip(file, mp3TagBytes(file))
	}
	length, sampleRate, isFrame := readMP3Frame(file)
	if !isFrame && !isTagged {
		return errUnsupportedFile
	}
	// No two MPEG versions share a sample rate, so an equal rate also means an equal version.
	_, nextSampleRate, goesOn := readMP3Frame(skip(file, length))
	if isFrame && (len(file) == length || goesOn && nextSampleRate == sampleRate) {
		return nil
	}
	return errBrokenFile
}

func mp3TagBytes(tag []byte) int {
	size := 0
	for _, sevenBits := range tag[mp3TagSizeOffset:mp3TagHeader] {
		size = size<<mp3TagSizeBits | int(sevenBits)
	}
	if tag[mp3TagFlagsOffset]&mp3TagHasFooter != 0 {
		size += mp3TagHeader
	}
	return mp3TagHeader + size
}

func readMP3Frame(file []byte) (length, sampleRate int, isFrame bool) {
	if len(file) < mp3FrameHeader {
		return 0, 0, false
	}
	header := binary.BigEndian.Uint32(file)
	version := mp3Versions[header>>mp3VersionShift&mp3VersionMask]
	bitrate := version.kilobits[header>>mp3BitrateShift&mp3BitrateMask] * bitsPerKilobit
	sampleRate = version.sampleRates[header>>mp3SampleRateShift&mp3SampleRateMask]
	// A zero in the tables is a value no frame header may have.
	if header>>mp3SyncShift != mp3Sync || header>>mp3LayerShift&mp3LayerMask != mp3LayerIII || bitrate == 0 || sampleRate == 0 {
		return 0, 0, false
	}
	padding := int(header >> mp3PaddingShift & mp3PaddingMask)
	return version.frameSamples/bitsPerByte*bitrate/sampleRate + padding, sampleRate, true
}
