package library

import (
	"encoding/binary"
	"io"
	"math"
	"math/bits"
)

// The pipe carries top-down BGRX and explicit presentation timestamps. A
// rawvideo pipe only has a constant frame rate, so it cannot represent a VFR
// source or the partial frames at the boundaries of a joined clip.
const aegFrameTimeBase = 1_000_000

func writeAegFrameStreamHeader(w io.Writer, width, height int) error {
	header := aegEBMLElement(nil, 0x1a45dfa3, []byte{
		0x42, 0x86, 0x81, 0x01, // EBMLVersion
		0x42, 0xf7, 0x81, 0x01, // EBMLReadVersion
		0x42, 0xf2, 0x81, 0x04, // EBMLMaxIDLength
		0x42, 0xf3, 0x81, 0x08, // EBMLMaxSizeLength
		0x42, 0x82, 0x88, 'm', 'a', 't', 'r', 'o', 's', 'k', 'a',
		0x42, 0x87, 0x81, 0x04, // DocTypeVersion
		0x42, 0x85, 0x81, 0x02, // DocTypeReadVersion
	})
	// The Segment has unknown size because the encoder reads it from a pipe.
	header = append(header, 0x18, 0x53, 0x80, 0x67, 0x01, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff)
	info := aegEBMLUint(nil, 0x2ad7b1, 1000) // Nanoseconds per timestamp tick.
	info = aegEBMLElement(info, 0x4d80, []byte("Nonoka X"))
	info = aegEBMLElement(info, 0x5741, []byte("Nonoka X"))
	header = aegEBMLElement(header, 0x1549a966, info)

	// VFW BITMAPINFOHEADER, with negative height for top-down 32-bit BI_RGB.
	var bitmap [40]byte
	binary.LittleEndian.PutUint32(bitmap[:4], uint32(len(bitmap)))
	binary.LittleEndian.PutUint32(bitmap[4:8], uint32(width))
	binary.LittleEndian.PutUint32(bitmap[8:12], uint32(-height))
	binary.LittleEndian.PutUint16(bitmap[12:14], 1)
	binary.LittleEndian.PutUint16(bitmap[14:16], 32)
	binary.LittleEndian.PutUint32(bitmap[20:24], uint32(width*height*4))

	track := aegEBMLUint(nil, 0xd7, 1) // TrackNumber
	track = aegEBMLUint(track, 0x73c5, 1)
	track = aegEBMLUint(track, 0x83, 1) // TrackType: video
	track = aegEBMLUint(track, 0x9c, 0) // FlagLacing
	track = aegEBMLElement(track, 0x86, []byte("V_MS/VFW/FOURCC"))
	track = aegEBMLElement(track, 0x63a2, bitmap[:])
	video := aegEBMLUint(nil, 0xb0, uint64(width))
	video = aegEBMLUint(video, 0xba, uint64(height))
	track = aegEBMLElement(track, 0xe0, video)
	header = aegEBMLElement(header, 0x1654ae6b, aegEBMLElement(nil, 0xae, track))
	_, err := w.Write(header)
	return err
}

func writeAegFrameStreamSample(w io.Writer, sample aegFrameSample, bgrx []byte) error {
	start, length := aegFrameSampleTicks(sample)
	var timestampBytes, durationBytes, blockBytes, groupBytes, clusterBytes [16]byte
	timestamp := aegEBMLUint(timestampBytes[:0], 0xe7, start)
	duration := aegEBMLUint(durationBytes[:0], 0x9b, length)
	// One frame per Cluster allows the Block's signed 16-bit relative timestamp
	// to stay zero at microsecond precision, including after long VFR gaps.
	block := aegEBMLHeader(blockBytes[:0], 0xa1, 4+len(bgrx))
	block = append(block, 0x81, 0, 0, 0) // Track 1, relative PTS 0, no flags.
	groupSize := len(block) + len(bgrx) + len(duration)
	group := aegEBMLHeader(groupBytes[:0], 0xa0, groupSize)
	cluster := aegEBMLHeader(clusterBytes[:0], 0x1f43b675, len(timestamp)+len(group)+groupSize)
	var metadataBytes [64]byte
	metadata := append(metadataBytes[:0], cluster...)
	metadata = append(metadata, timestamp...)
	metadata = append(metadata, group...)
	metadata = append(metadata, block...)
	if _, err := w.Write(metadata); err != nil {
		return err
	}
	if _, err := w.Write(bgrx); err != nil {
		return err
	}
	_, err := w.Write(duration)
	return err
}

func aegFrameSampleTicks(sample aegFrameSample) (start, length uint64) {
	start = uint64(math.Round(sample.seconds * aegFrameTimeBase))
	end := uint64(math.Round((sample.seconds + sample.duration) * aegFrameTimeBase))
	return start, max(end-start, 1)
}

func aegEBMLUint(dst []byte, id uint32, value uint64) []byte {
	width := max(1, (bits.Len64(value)+7)/8)
	var encoded [8]byte
	binary.BigEndian.PutUint64(encoded[:], value)
	return aegEBMLElement(dst, id, encoded[len(encoded)-width:])
}

func aegEBMLElement(dst []byte, id uint32, payload []byte) []byte {
	return append(aegEBMLHeader(dst, id, len(payload)), payload...)
}

func aegEBMLHeader(dst []byte, id uint32, size int) []byte {
	var encodedID [4]byte
	binary.BigEndian.PutUint32(encodedID[:], id)
	dst = append(dst, encodedID[len(encodedID)-(bits.Len32(id)+7)/8:]...)
	sizeWidth := (bits.Len64(uint64(size)+1) + 6) / 7 // All-ones is reserved for unknown size.
	var encodedSize [8]byte
	binary.BigEndian.PutUint64(encodedSize[:], uint64(size)|(1<<(7*sizeWidth)))
	return append(dst, encodedSize[len(encodedSize)-sizeWidth:]...)
}
