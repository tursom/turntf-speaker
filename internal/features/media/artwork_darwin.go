//go:build darwin && cgo

package media

/*
#cgo LDFLAGS: -framework ImageIO -framework CoreFoundation

#include <ImageIO/ImageIO.h>
#include <CoreFoundation/CoreFoundation.h>
#include <stdlib.h>
#include <string.h>

static int transcodeArtworkJPEG(
	const void *inData,
	size_t inLen,
	int maxPixelSize,
	double quality,
	void **outData,
	size_t *outLen
) {
	if (inData == NULL || inLen == 0 || outData == NULL || outLen == NULL) {
		return -1;
	}
	*outData = NULL;
	*outLen = 0;

	CFDataRef srcData = CFDataCreateWithBytesNoCopy(
		kCFAllocatorDefault,
		(const UInt8 *)inData,
		(CFIndex)inLen,
		kCFAllocatorNull
	);
	if (srcData == NULL) {
		return -2;
	}

	CGImageSourceRef src = CGImageSourceCreateWithData(srcData, NULL);
	CFRelease(srcData);
	if (src == NULL) {
		return -3;
	}

	CFStringRef optKeys[3] = {
		kCGImageSourceCreateThumbnailFromImageAlways,
		kCGImageSourceThumbnailMaxPixelSize,
		kCGImageSourceCreateThumbnailWithTransform
	};
	CFNumberRef maxPxNum = CFNumberCreate(kCFAllocatorDefault, kCFNumberIntType, &maxPixelSize);
	CFTypeRef optVals[3] = {
		kCFBooleanTrue,
		maxPxNum,
		kCFBooleanTrue
	};
	CFDictionaryRef thumbOpts = CFDictionaryCreate(
		kCFAllocatorDefault,
		(const void **)optKeys,
		(const void **)optVals,
		3,
		&kCFTypeDictionaryKeyCallBacks,
		&kCFTypeDictionaryValueCallBacks
	);
	CFRelease(maxPxNum);
	if (thumbOpts == NULL) {
		CFRelease(src);
		return -4;
	}

	CGImageRef thumb = CGImageSourceCreateThumbnailAtIndex(src, 0, thumbOpts);
	CFRelease(thumbOpts);
	CFRelease(src);
	if (thumb == NULL) {
		return -5;
	}

	CFMutableDataRef dstData = CFDataCreateMutable(kCFAllocatorDefault, 0);
	if (dstData == NULL) {
		CGImageRelease(thumb);
		return -6;
	}

	CGImageDestinationRef dst = CGImageDestinationCreateWithData(
		dstData,
		CFSTR("public.jpeg"),
		1,
		NULL
	);
	if (dst == NULL) {
		CFRelease(dstData);
		CGImageRelease(thumb);
		return -7;
	}

	CFNumberRef qualNum = CFNumberCreate(kCFAllocatorDefault, kCFNumberDoubleType, &quality);
	CFStringRef dstKeys[1] = { kCGImageDestinationLossyCompressionQuality };
	CFTypeRef dstVals[1] = { qualNum };
	CFDictionaryRef dstProps = CFDictionaryCreate(
		kCFAllocatorDefault,
		(const void **)dstKeys,
		(const void **)dstVals,
		1,
		&kCFTypeDictionaryKeyCallBacks,
		&kCFTypeDictionaryValueCallBacks
	);
	CFRelease(qualNum);

	CGImageDestinationAddImage(dst, thumb, dstProps);
	if (dstProps != NULL) {
		CFRelease(dstProps);
	}
	CGImageRelease(thumb);

	Boolean ok = CGImageDestinationFinalize(dst);
	CFRelease(dst);
	if (!ok) {
		CFRelease(dstData);
		return -8;
	}

	CFIndex len = CFDataGetLength(dstData);
	if (len <= 0) {
		CFRelease(dstData);
		return -9;
	}
	void *buf = malloc((size_t)len);
	if (buf == NULL) {
		CFRelease(dstData);
		return -10;
	}
	memcpy(buf, CFDataGetBytePtr(dstData), (size_t)len);
	CFRelease(dstData);

	*outData = buf;
	*outLen = (size_t)len;
	return 0;
}
*/
import "C"

import (
	"unsafe"
)

func transcodeArtwork(raw []byte, rawMime string, maxDim, quality int) ([]byte, string, error) {
	if len(raw) == 0 {
		return nil, "", nil
	}
	var outPtr unsafe.Pointer
	var outLen C.size_t
	rc := C.transcodeArtworkJPEG(
		unsafe.Pointer(&raw[0]),
		C.size_t(len(raw)),
		C.int(maxDim),
		C.double(float64(quality)/100.0),
		&outPtr,
		&outLen,
	)
	if rc == 0 && outPtr != nil && outLen > 0 {
		defer C.free(outPtr)
		return C.GoBytes(outPtr, C.int(outLen)), "image/jpeg", nil
	}
	return transcodeArtworkFallback(raw, rawMime, maxDim, quality)
}
