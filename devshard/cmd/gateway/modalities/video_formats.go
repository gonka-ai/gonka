package modalities

import "encoding/binary"

// The bytes that open and frame a file of each video format, and name the parts a player needs. See README.md, "Files".
const (
	mp4BoxHeader         = 8
	mp4LargeBoxHeader    = 16
	mp4BoxTypeOffset     = 4
	mp4BoxToTheEnd       = 0
	mp4BoxHasLargeLength = 1
	mp4UnknownLength     = 0
	mp4FileType          = "ftyp"
	mp4MovieBox          = "moov"
	mp4TrackBox          = "trak"
	mp4VideoHandler      = "vide"

	webmSignature = "\x1a\x45\xdf\xa3"
	webmSegment   = "\x18\x53\x80\x67"
	webmTracks    = "\x16\x54\xae\x6b"
	webmCluster   = "\x1f\x43\xb6\x75"
)

func opensAsMP4(file []byte) bool { return hasAt(file, mp4BoxTypeOffset, mp4FileType) }

func isWholeWebM(file []byte) bool { return containsAll(file, webmSegment, webmTracks, webmCluster) }

func isWholeMP4(file []byte) bool {
	hasPicture := false
	for len(file) > 0 {
		length, known := mp4BoxLength(file)
		if !known {
			return false
		}
		if hasAt(file, mp4BoxTypeOffset, mp4MovieBox) {
			hasPicture = hasPicture || containsAll(file[:length], mp4TrackBox, mp4VideoHandler)
		}
		file = file[length:]
	}
	return hasPicture
}

func mp4BoxLength(file []byte) (length uint64, known bool) {
	if len(file) < mp4BoxHeader {
		return mp4UnknownLength, false
	}
	header := uint64(mp4BoxHeader)
	length = uint64(binary.BigEndian.Uint32(file))
	switch length {
	case mp4BoxToTheEnd:
		return uint64(len(file)), true
	case mp4BoxHasLargeLength:
		if len(file) < mp4LargeBoxHeader {
			return mp4UnknownLength, false
		}
		header, length = mp4LargeBoxHeader, binary.BigEndian.Uint64(file[mp4BoxHeader:])
	}
	return length, length >= header && length <= uint64(len(file))
}
