//go:build darwin && cgo

package media

/*
#cgo CFLAGS: -x objective-c
#cgo LDFLAGS: -framework Cocoa -framework IOKit -framework CoreGraphics

#import <Cocoa/Cocoa.h>
#import <IOKit/hidsystem/ev_keymap.h>

static int postMediaKey(int keyCode) {
	@autoreleasepool {
		NSEvent *down = [NSEvent otherEventWithType:NSEventTypeSystemDefined
		                                   location:NSZeroPoint
		                              modifierFlags:0xa00
		                                  timestamp:0
		                               windowNumber:0
		                                    context:nil
		                                    subtype:8
		                                      data1:((keyCode << 16) | (0xa << 8))
		                                      data2:-1];
		NSEvent *up = [NSEvent otherEventWithType:NSEventTypeSystemDefined
		                                 location:NSZeroPoint
		                            modifierFlags:0xb00
		                                timestamp:0
		                             windowNumber:0
		                                  context:nil
		                                  subtype:8
		                                    data1:((keyCode << 16) | (0xb << 8))
		                                    data2:-1];
		if (down == nil || up == nil) {
			return -1;
		}
		CGEventRef downRef = [down CGEvent];
		CGEventRef upRef = [up CGEvent];
		if (downRef == NULL || upRef == NULL) {
			return -1;
		}
		CGEventPost(kCGHIDEventTap, downRef);
		CGEventPost(kCGHIDEventTap, upRef);
		return 0;
	}
}
*/
import "C"

import "fmt"

type SystemHIDBackend struct{}

func (SystemHIDBackend) SendMediaKey(key MediaKey) error {
	var code C.int
	switch key {
	case MediaKeyPlayPause:
		code = C.NX_KEYTYPE_PLAY
	case MediaKeyNext:
		code = C.NX_KEYTYPE_NEXT
	case MediaKeyPrevious:
		code = C.NX_KEYTYPE_PREVIOUS
	default:
		return fmt.Errorf("unsupported HID media key %q", key)
	}
	if rc := C.postMediaKey(code); rc != 0 {
		return fmt.Errorf("failed to post HID media key %q", key)
	}
	return nil
}
