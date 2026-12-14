//go:build darwin && cgo

package audio

/*
#cgo darwin pkg-config: opus
#cgo darwin LDFLAGS: -framework CoreAudio -framework AudioToolbox -framework AudioUnit -framework CoreFoundation

#include <AudioToolbox/AudioToolbox.h>
#include <AudioUnit/AudioUnit.h>
#include <CoreAudio/CoreAudio.h>
#include <CoreFoundation/CoreFoundation.h>
#include <dispatch/dispatch.h>
#include <opus.h>
#include <stdatomic.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>

#define CA_SAMPLE_RATE 48000
#define CA_CHANNELS 2
#define CA_MAX_FRAMES_PER_SLICE 4096
#define CA_RING_FRAMES 65536

typedef struct {
	AudioComponentInstance unit;
	AudioDeviceID device_id;
	OpusEncoder *encoder;
	dispatch_semaphore_t data_sem;

	float *ring;          // CA_RING_FRAMES * CA_CHANNELS
	float *render_buf;    // CA_MAX_FRAMES_PER_SLICE * CA_CHANNELS
	float *pcm_buf;       // frame_samples * CA_CHANNELS

	uint32_t frame_samples;
	uint32_t actual_buffer_frames;
	double hw_sample_rate;
	uint32_t hw_channels;

	_Atomic uint64_t write_pos;
	_Atomic uint64_t read_pos;
	_Atomic uint64_t dropped_frames;
	_Atomic int32_t stopped;
	_Atomic OSStatus last_render_err;
} ca_capture_ctx;

static int ca_device_input_channels(AudioDeviceID dev_id) {
	AudioObjectPropertyAddress addr = {
		kAudioDevicePropertyStreamConfiguration,
		kAudioDevicePropertyScopeInput,
		kAudioObjectPropertyElementMain
	};
	UInt32 size = 0;
	if (AudioObjectGetPropertyDataSize(dev_id, &addr, 0, NULL, &size) != noErr || size == 0) {
		return 0;
	}
	AudioBufferList *abl = (AudioBufferList *)malloc(size);
	if (!abl) {
		return 0;
	}
	int total = 0;
	if (AudioObjectGetPropertyData(dev_id, &addr, 0, NULL, &size, abl) == noErr) {
		for (UInt32 i = 0; i < abl->mNumberBuffers; i++) {
			total += (int)abl->mBuffers[i].mNumberChannels;
		}
	}
	free(abl);
	return total;
}

static AudioDeviceID ca_find_input_device(const char *target_name) {
	if (!target_name || target_name[0] == '\0') {
		AudioDeviceID def_id = kAudioObjectUnknown;
		UInt32 size = sizeof(def_id);
		AudioObjectPropertyAddress addr = {
			kAudioHardwarePropertyDefaultInputDevice,
			kAudioObjectPropertyScopeGlobal,
			kAudioObjectPropertyElementMain
		};
		if (AudioObjectGetPropertyData(kAudioObjectSystemObject, &addr, 0, NULL, &size, &def_id) == noErr) {
			return def_id;
		}
		return kAudioObjectUnknown;
	}

	AudioObjectPropertyAddress devs_addr = {
		kAudioHardwarePropertyDevices,
		kAudioObjectPropertyScopeGlobal,
		kAudioObjectPropertyElementMain
	};
	UInt32 size = 0;
	if (AudioObjectGetPropertyDataSize(kAudioObjectSystemObject, &devs_addr, 0, NULL, &size) != noErr || size == 0) {
		return kAudioObjectUnknown;
	}
	UInt32 count = size / sizeof(AudioDeviceID);
	AudioDeviceID *devs = (AudioDeviceID *)malloc(size);
	if (!devs) {
		return kAudioObjectUnknown;
	}
	AudioDeviceID matched = kAudioObjectUnknown;
	if (AudioObjectGetPropertyData(kAudioObjectSystemObject, &devs_addr, 0, NULL, &size, devs) == noErr) {
		AudioObjectPropertyAddress name_addr = {
			kAudioObjectPropertyName,
			kAudioObjectPropertyScopeGlobal,
			kAudioObjectPropertyElementMain
		};
		for (UInt32 i = 0; i < count; i++) {
			if (ca_device_input_channels(devs[i]) <= 0) {
				continue;
			}
			CFStringRef cf_name = NULL;
			UInt32 name_size = sizeof(cf_name);
			if (AudioObjectGetPropertyData(devs[i], &name_addr, 0, NULL, &name_size, &cf_name) == noErr && cf_name != NULL) {
				char buf[256];
				Boolean ok = CFStringGetCString(cf_name, buf, sizeof(buf), kCFStringEncodingUTF8);
				CFRelease(cf_name);
				if (ok && strcmp(buf, target_name) == 0) {
					matched = devs[i];
					break;
				}
			}
		}
	}
	free(devs);
	return matched;
}

static OSStatus ca_input_callback(
	void *inRefCon,
	AudioUnitRenderActionFlags *ioActionFlags,
	const AudioTimeStamp *inTimeStamp,
	UInt32 inBusNumber,
	UInt32 inNumberFrames,
	AudioBufferList *ioData
) {
	(void)ioData;
	ca_capture_ctx *ctx = (ca_capture_ctx *)inRefCon;
	if (!ctx || atomic_load_explicit(&ctx->stopped, memory_order_acquire) != 0) {
		return noErr;
	}
	if (inNumberFrames == 0) {
		return noErr;
	}
	if (inNumberFrames > CA_MAX_FRAMES_PER_SLICE) {
		atomic_fetch_add_explicit(&ctx->dropped_frames, inNumberFrames, memory_order_relaxed);
		return noErr;
	}

	AudioBufferList abl;
	abl.mNumberBuffers = 1;
	abl.mBuffers[0].mNumberChannels = CA_CHANNELS;
	abl.mBuffers[0].mDataByteSize = inNumberFrames * CA_CHANNELS * sizeof(float);
	abl.mBuffers[0].mData = ctx->render_buf;

	OSStatus err = AudioUnitRender(ctx->unit, ioActionFlags, inTimeStamp, inBusNumber, inNumberFrames, &abl);
	if (err != noErr) {
		atomic_store_explicit(&ctx->last_render_err, err, memory_order_release);
		return err;
	}

	uint32_t frames = abl.mBuffers[0].mDataByteSize / (CA_CHANNELS * sizeof(float));
	if (frames == 0) {
		return noErr;
	}

	uint64_t w = atomic_load_explicit(&ctx->write_pos, memory_order_relaxed);
	uint64_t r = atomic_load_explicit(&ctx->read_pos, memory_order_acquire);
	uint64_t free_frames = CA_RING_FRAMES - (w - r);
	uint32_t to_write = frames;
	if ((uint64_t)to_write > free_frames) {
		uint32_t dropped = (uint32_t)((uint64_t)to_write - free_frames);
		atomic_fetch_add_explicit(&ctx->dropped_frames, dropped, memory_order_relaxed);
		to_write = (uint32_t)free_frames;
	}
	if (to_write > 0) {
		uint32_t idx = (uint32_t)(w & (CA_RING_FRAMES - 1));
		uint32_t first = CA_RING_FRAMES - idx;
		if (first > to_write) {
			first = to_write;
		}
		memcpy(ctx->ring + ((size_t)idx * CA_CHANNELS),
		       ctx->render_buf,
		       (size_t)first * CA_CHANNELS * sizeof(float));
		uint32_t rem = to_write - first;
		if (rem > 0) {
			memcpy(ctx->ring,
			       ctx->render_buf + ((size_t)first * CA_CHANNELS),
			       (size_t)rem * CA_CHANNELS * sizeof(float));
		}
		w += to_write;
		atomic_store_explicit(&ctx->write_pos, w, memory_order_release);
		if (w - r >= ctx->frame_samples) {
			dispatch_semaphore_signal(ctx->data_sem);
		}
	}
	return noErr;
}

static void ca_capture_destroy(ca_capture_ctx *ctx) {
	if (!ctx) {
		return;
	}
	if (ctx->unit) {
		AudioOutputUnitStop(ctx->unit);
		AudioUnitUninitialize(ctx->unit);
		AudioComponentInstanceDispose(ctx->unit);
		ctx->unit = NULL;
	}
	if (ctx->encoder) {
		opus_encoder_destroy(ctx->encoder);
		ctx->encoder = NULL;
	}
	if (ctx->data_sem) {
		dispatch_release(ctx->data_sem);
		ctx->data_sem = NULL;
	}
	free(ctx->ring);
	free(ctx->render_buf);
	free(ctx->pcm_buf);
	free(ctx);
}

static ca_capture_ctx *ca_capture_start(
	const char *device_name,
	int bitrate_bps,
	uint32_t frame_samples,
	uint32_t requested_buf_frames,
	char *err_buf,
	size_t err_buf_len
) {
	AudioDeviceID dev_id = ca_find_input_device(device_name);
	if (dev_id == kAudioObjectUnknown) {
		snprintf(err_buf, err_buf_len, "CoreAudio input device %s not found", device_name ? device_name : "<default>");
		return NULL;
	}

	ca_capture_ctx *ctx = (ca_capture_ctx *)calloc(1, sizeof(ca_capture_ctx));
	if (!ctx) {
		snprintf(err_buf, err_buf_len, "out of memory allocating CoreAudio capture context");
		return NULL;
	}
	ctx->device_id = dev_id;
	ctx->frame_samples = frame_samples;
	ctx->data_sem = dispatch_semaphore_create(0);
	ctx->ring = (float *)calloc((size_t)CA_RING_FRAMES * CA_CHANNELS, sizeof(float));
	ctx->render_buf = (float *)calloc((size_t)CA_MAX_FRAMES_PER_SLICE * CA_CHANNELS, sizeof(float));
	ctx->pcm_buf = (float *)calloc((size_t)frame_samples * CA_CHANNELS, sizeof(float));
	if (!ctx->data_sem || !ctx->ring || !ctx->render_buf || !ctx->pcm_buf) {
		snprintf(err_buf, err_buf_len, "out of memory allocating CoreAudio audio buffers");
		ca_capture_destroy(ctx);
		return NULL;
	}

	int opus_err = OPUS_OK;
	ctx->encoder = opus_encoder_create(CA_SAMPLE_RATE, CA_CHANNELS, OPUS_APPLICATION_RESTRICTED_LOWDELAY, &opus_err);
	if (!ctx->encoder || opus_err != OPUS_OK) {
		snprintf(err_buf, err_buf_len, "opus_encoder_create failed: %s", opus_strerror(opus_err));
		ca_capture_destroy(ctx);
		return NULL;
	}
	opus_encoder_ctl(ctx->encoder, OPUS_SET_BITRATE(bitrate_bps));
	opus_encoder_ctl(ctx->encoder, OPUS_SET_VBR(1));
	opus_encoder_ctl(ctx->encoder, OPUS_SET_COMPLEXITY(6));
	opus_encoder_ctl(ctx->encoder, OPUS_SET_SIGNAL(OPUS_SIGNAL_MUSIC));

	AudioComponentDescription desc = {
		kAudioUnitType_Output,
		kAudioUnitSubType_HALOutput,
		kAudioUnitManufacturer_Apple,
		0,
		0
	};
	AudioComponent comp = AudioComponentFindNext(NULL, &desc);
	if (!comp) {
		snprintf(err_buf, err_buf_len, "AudioComponentFindNext(kAudioUnitSubType_HALOutput) returned NULL");
		ca_capture_destroy(ctx);
		return NULL;
	}
	OSStatus status = AudioComponentInstanceNew(comp, &ctx->unit);
	if (status != noErr || !ctx->unit) {
		snprintf(err_buf, err_buf_len, "AudioComponentInstanceNew failed: OSStatus=%d", (int)status);
		ca_capture_destroy(ctx);
		return NULL;
	}

	UInt32 enable_io = 1;
	status = AudioUnitSetProperty(ctx->unit, kAudioOutputUnitProperty_EnableIO, kAudioUnitScope_Input, 1, &enable_io, sizeof(enable_io));
	if (status != noErr) {
		snprintf(err_buf, err_buf_len, "EnableIO(input, bus 1) failed: OSStatus=%d", (int)status);
		ca_capture_destroy(ctx);
		return NULL;
	}
	UInt32 disable_io = 0;
	status = AudioUnitSetProperty(ctx->unit, kAudioOutputUnitProperty_EnableIO, kAudioUnitScope_Output, 0, &disable_io, sizeof(disable_io));
	if (status != noErr) {
		snprintf(err_buf, err_buf_len, "EnableIO(output, bus 0) failed: OSStatus=%d", (int)status);
		ca_capture_destroy(ctx);
		return NULL;
	}

	status = AudioUnitSetProperty(ctx->unit, kAudioOutputUnitProperty_CurrentDevice, kAudioUnitScope_Global, 0, &dev_id, sizeof(dev_id));
	if (status != noErr) {
		snprintf(err_buf, err_buf_len, "SetCurrentDevice failed: OSStatus=%d", (int)status);
		ca_capture_destroy(ctx);
		return NULL;
	}

	// Best-effort low-latency buffer frame size on the CoreAudio device.
	if (requested_buf_frames > 0) {
		UInt32 target_frames = requested_buf_frames;
		AudioValueRange range = {0, 0};
		UInt32 rsize = sizeof(range);
		AudioObjectPropertyAddress range_addr = {
			kAudioDevicePropertyBufferFrameSizeRange,
			kAudioDevicePropertyScopeInput,
			kAudioObjectPropertyElementMain
		};
		if (AudioObjectGetPropertyData(dev_id, &range_addr, 0, NULL, &rsize, &range) == noErr) {
			if (target_frames < (UInt32)range.mMinimum) {
				target_frames = (UInt32)range.mMinimum;
			}
			if (range.mMaximum > 0 && target_frames > (UInt32)range.mMaximum) {
				target_frames = (UInt32)range.mMaximum;
			}
		}
		AudioObjectPropertyAddress buf_addr = {
			kAudioDevicePropertyBufferFrameSize,
			kAudioDevicePropertyScopeInput,
			kAudioObjectPropertyElementMain
		};
		AudioObjectSetPropertyData(dev_id, &buf_addr, 0, NULL, sizeof(target_frames), &target_frames);
	}
	{
		UInt32 actual = 0;
		UInt32 asize = sizeof(actual);
		AudioObjectPropertyAddress buf_addr = {
			kAudioDevicePropertyBufferFrameSize,
			kAudioDevicePropertyScopeInput,
			kAudioObjectPropertyElementMain
		};
		if (AudioObjectGetPropertyData(dev_id, &buf_addr, 0, NULL, &asize, &actual) == noErr) {
			ctx->actual_buffer_frames = actual;
		}
	}

	// Prefer 48 kHz nominal sample rate on the virtual device to avoid unnecessary resampling.
	{
		Float64 sr = 0;
		UInt32 sr_size = sizeof(sr);
		AudioObjectPropertyAddress sr_addr = {
			kAudioDevicePropertyNominalSampleRate,
			kAudioObjectPropertyScopeGlobal,
			kAudioObjectPropertyElementMain
		};
		if (AudioObjectGetPropertyData(dev_id, &sr_addr, 0, NULL, &sr_size, &sr) == noErr && sr != (Float64)CA_SAMPLE_RATE) {
			Float64 desired = (Float64)CA_SAMPLE_RATE;
			AudioObjectSetPropertyData(dev_id, &sr_addr, 0, NULL, sizeof(desired), &desired);
		}
	}

	AudioStreamBasicDescription hw_fmt;
	UInt32 hw_size = sizeof(hw_fmt);
	if (AudioUnitGetProperty(ctx->unit, kAudioUnitProperty_StreamFormat, kAudioUnitScope_Input, 1, &hw_fmt, &hw_size) == noErr) {
		ctx->hw_sample_rate = hw_fmt.mSampleRate;
		ctx->hw_channels = hw_fmt.mChannelsPerFrame;
	}

	AudioStreamBasicDescription client_fmt;
	memset(&client_fmt, 0, sizeof(client_fmt));
	client_fmt.mSampleRate = (Float64)CA_SAMPLE_RATE;
	client_fmt.mFormatID = kAudioFormatLinearPCM;
	client_fmt.mFormatFlags = kAudioFormatFlagIsFloat | kAudioFormatFlagIsPacked;
	client_fmt.mBitsPerChannel = 32;
	client_fmt.mChannelsPerFrame = CA_CHANNELS;
	client_fmt.mFramesPerPacket = 1;
	client_fmt.mBytesPerFrame = CA_CHANNELS * sizeof(float);
	client_fmt.mBytesPerPacket = CA_CHANNELS * sizeof(float);

	status = AudioUnitSetProperty(ctx->unit, kAudioUnitProperty_StreamFormat, kAudioUnitScope_Output, 1, &client_fmt, sizeof(client_fmt));
	if (status != noErr) {
		snprintf(err_buf, err_buf_len, "SetStreamFormat(48kHz stereo float32) failed: OSStatus=%d", (int)status);
		ca_capture_destroy(ctx);
		return NULL;
	}

	UInt32 max_frames = CA_MAX_FRAMES_PER_SLICE;
	status = AudioUnitSetProperty(ctx->unit, kAudioUnitProperty_MaximumFramesPerSlice, kAudioUnitScope_Global, 0, &max_frames, sizeof(max_frames));
	if (status != noErr) {
		snprintf(err_buf, err_buf_len, "SetMaximumFramesPerSlice failed: OSStatus=%d", (int)status);
		ca_capture_destroy(ctx);
		return NULL;
	}

	AURenderCallbackStruct cb;
	cb.inputProc = ca_input_callback;
	cb.inputProcRefCon = ctx;
	status = AudioUnitSetProperty(ctx->unit, kAudioOutputUnitProperty_SetInputCallback, kAudioUnitScope_Global, 0, &cb, sizeof(cb));
	if (status != noErr) {
		snprintf(err_buf, err_buf_len, "SetInputCallback failed: OSStatus=%d", (int)status);
		ca_capture_destroy(ctx);
		return NULL;
	}

	status = AudioUnitInitialize(ctx->unit);
	if (status != noErr) {
		snprintf(err_buf, err_buf_len, "AudioUnitInitialize failed: OSStatus=%d", (int)status);
		ca_capture_destroy(ctx);
		return NULL;
	}

	status = AudioOutputUnitStart(ctx->unit);
	if (status != noErr) {
		snprintf(err_buf, err_buf_len, "AudioOutputUnitStart failed: OSStatus=%d", (int)status);
		ca_capture_destroy(ctx);
		return NULL;
	}
	return ctx;
}

static void ca_capture_stop(ca_capture_ctx *ctx) {
	if (!ctx) {
		return;
	}
	atomic_store_explicit(&ctx->stopped, 1, memory_order_release);
	if (ctx->unit) {
		AudioOutputUnitStop(ctx->unit);
	}
	if (ctx->data_sem) {
		dispatch_semaphore_signal(ctx->data_sem);
	}
}

// Returns >0: encoded Opus bytes; 0: timeout (no full frame yet); -1: stopped; -2: render error; -3: opus error.
static int ca_capture_read_opus(ca_capture_ctx *ctx, unsigned char *out_buf, int out_cap, int timeout_ms, int *err_code_out) {
	if (!ctx) {
		return -1;
	}
	for (;;) {
		if (atomic_load_explicit(&ctx->stopped, memory_order_acquire) != 0) {
			return -1;
		}
		OSStatus render_err = atomic_load_explicit(&ctx->last_render_err, memory_order_acquire);
		if (render_err != noErr) {
			if (err_code_out) {
				*err_code_out = (int)render_err;
			}
			return -2;
		}

		uint64_t r = atomic_load_explicit(&ctx->read_pos, memory_order_relaxed);
		uint64_t w = atomic_load_explicit(&ctx->write_pos, memory_order_acquire);
		if (w - r >= ctx->frame_samples) {
			uint32_t idx = (uint32_t)(r & (CA_RING_FRAMES - 1));
			uint32_t first = CA_RING_FRAMES - idx;
			if (first > ctx->frame_samples) {
				first = ctx->frame_samples;
			}
			memcpy(ctx->pcm_buf,
			       ctx->ring + ((size_t)idx * CA_CHANNELS),
			       (size_t)first * CA_CHANNELS * sizeof(float));
			uint32_t rem = ctx->frame_samples - first;
			if (rem > 0) {
				memcpy(ctx->pcm_buf + ((size_t)first * CA_CHANNELS),
				       ctx->ring,
				       (size_t)rem * CA_CHANNELS * sizeof(float));
			}
			atomic_store_explicit(&ctx->read_pos, r + ctx->frame_samples, memory_order_release);

			int n = opus_encode_float(ctx->encoder, ctx->pcm_buf, (int)ctx->frame_samples, out_buf, out_cap);
			if (n < 0) {
				if (err_code_out) {
					*err_code_out = n;
				}
				return -3;
			}
			return n;
		}

		dispatch_time_t dl = dispatch_time(DISPATCH_TIME_NOW, (int64_t)timeout_ms * NSEC_PER_MSEC);
		if (dispatch_semaphore_wait(ctx->data_sem, dl) != 0) {
			return 0;
		}
	}
}

static uint64_t ca_capture_dropped_frames(ca_capture_ctx *ctx) {
	if (!ctx) {
		return 0;
	}
	return atomic_load_explicit(&ctx->dropped_frames, memory_order_relaxed);
}

static const char *ca_opus_version(void) {
	return opus_get_version_string();
}

static int ca_has_input_device(const char *device_name) {
	return ca_find_input_device(device_name) != kAudioObjectUnknown ? 1 : 0;
}
*/
import "C"

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"runtime"
	"sync"
	"time"
	"unsafe"
)

const (
	opusSampleRateHz   = 48000
	opusRTPPayloadType = 96
	rtpHeaderSize      = 12
	maxOpusPacketBytes = 4000
)

func CoreAudioSupported() bool { return true }

// CoreAudioCaptureInfo describes native CoreAudio + libopus availability for diagnostics.
func CoreAudioCaptureInfo(device string) (opusVersion string, deviceFound bool) {
	opusVersion = C.GoString(C.ca_opus_version())
	cDev := C.CString(device)
	defer C.free(unsafe.Pointer(cDev))
	deviceFound = C.ca_has_input_device(cDev) != 0
	return opusVersion, deviceFound
}

// CoreAudioCapture captures macOS audio directly via CoreAudio AUHAL, encodes Opus in-process
// via libopus, and emits RFC 3550/7587 RTP packets without spawning ffmpeg.
type CoreAudioCapture struct {
	Logger Logger

	mu     sync.Mutex
	caCtx  *C.ca_capture_ctx
	cancel context.CancelFunc
	done   chan error
}

func NewCoreAudioCapture(logger Logger) *CoreAudioCapture {
	return &CoreAudioCapture{Logger: logger}
}

func (c *CoreAudioCapture) ActiveBackend() string { return "coreaudio" }

func (c *CoreAudioCapture) Start(ctx context.Context, spec CaptureSpec) (<-chan error, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.caCtx != nil {
		return nil, errors.New("coreaudio capture already running")
	}

	bitrateBps, err := ParseBitrateBps(spec.Bitrate)
	if err != nil {
		return nil, err
	}
	frameDurMs := spec.FrameDurationMs
	if frameDurMs <= 0 {
		frameDurMs = 20
	}
	frameSamples := uint32((opusSampleRateHz * frameDurMs) / 1000)
	bufFrames := spec.BufferFrames
	if bufFrames <= 0 {
		bufFrames = 256
	}

	var fallbackUDP *net.UDPConn
	sink := spec.OnPacket
	if sink == nil {
		if spec.LocalRTPPort <= 0 {
			return nil, errors.New("coreaudio capture requires OnPacket or LocalRTPPort")
		}
		conn, err := net.DialUDP("udp4", nil, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: spec.LocalRTPPort})
		if err != nil {
			return nil, fmt.Errorf("dial local RTP port %d: %w", spec.LocalRTPPort, err)
		}
		fallbackUDP = conn
		sink = func(payload []byte) error {
			_, writeErr := conn.Write(payload)
			return writeErr
		}
	}

	cDev := C.CString(spec.Device)
	defer C.free(unsafe.Pointer(cDev))
	errBuf := make([]C.char, 256)
	caCtx := C.ca_capture_start(
		cDev,
		C.int(bitrateBps),
		C.uint32_t(frameSamples),
		C.uint32_t(bufFrames),
		&errBuf[0],
		C.size_t(len(errBuf)),
	)
	if caCtx == nil {
		if fallbackUDP != nil {
			_ = fallbackUDP.Close()
		}
		return nil, errors.New(C.GoString(&errBuf[0]))
	}

	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	c.caCtx = caCtx
	c.cancel = cancel
	c.done = done

	if c.Logger != nil {
		c.Logger.Printf(
			"coreaudio capture started (device=%q, hw_rate=%.0fHz, hw_ch=%d, io_buf=%d frames, opus=%dbps, frame=%dms)",
			spec.Device,
			float64(caCtx.hw_sample_rate),
			uint32(caCtx.hw_channels),
			uint32(caCtx.actual_buffer_frames),
			bitrateBps,
			frameDurMs,
		)
	}

	go c.runEncoderLoop(runCtx, caCtx, frameSamples, sink, fallbackUDP, done)
	return done, nil
}

func (c *CoreAudioCapture) runEncoderLoop(
	ctx context.Context,
	caCtx *C.ca_capture_ctx,
	frameSamples uint32,
	sink func([]byte) error,
	fallbackUDP *net.UDPConn,
	done chan error,
) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	defer func() {
		C.ca_capture_stop(caCtx)
		dropped := uint64(C.ca_capture_dropped_frames(caCtx))
		C.ca_capture_destroy(caCtx)
		if fallbackUDP != nil {
			_ = fallbackUDP.Close()
		}
		c.mu.Lock()
		if c.caCtx == caCtx {
			c.caCtx = nil
		}
		c.mu.Unlock()
		if dropped > 0 && c.Logger != nil {
			c.Logger.Printf("coreaudio capture stopped (dropped_frames=%d)", dropped)
		}
	}()

	var randSeed [8]byte
	_, _ = rand.Read(randSeed[:])
	seq := binary.BigEndian.Uint16(randSeed[0:2])
	ts := binary.BigEndian.Uint32(randSeed[2:6])
	ssrc := binary.BigEndian.Uint32(randSeed[4:8])
	if ssrc == 0 {
		ssrc = 0x5453504B
	}

	pktBuf := make([]byte, rtpHeaderSize+maxOpusPacketBytes)
	pktBuf[0] = 0x80
	pktBuf[1] = opusRTPPayloadType & 0x7F
	binary.BigEndian.PutUint32(pktBuf[8:12], ssrc)

	var exitErr error
	for {
		if ctx.Err() != nil {
			break
		}
		var errCode C.int
		n := int(C.ca_capture_read_opus(
			caCtx,
			(*C.uchar)(unsafe.Pointer(&pktBuf[rtpHeaderSize])),
			C.int(maxOpusPacketBytes),
			C.int(100),
			&errCode,
		))
		if n == 0 {
			continue
		}
		if n == -1 {
			break
		}
		if n == -2 {
			exitErr = fmt.Errorf("coreaudio AudioUnitRender error (OSStatus=%d)", int(errCode))
			break
		}
		if n == -3 {
			exitErr = fmt.Errorf("opus_encode_float error (%d)", int(errCode))
			break
		}
		if n < 0 {
			exitErr = fmt.Errorf("coreaudio capture failed (%d)", n)
			break
		}

		binary.BigEndian.PutUint16(pktBuf[2:4], seq)
		binary.BigEndian.PutUint32(pktBuf[4:8], ts)
		seq++
		ts += frameSamples

		_ = sink(pktBuf[:rtpHeaderSize+n])
	}

	done <- exitErr
	close(done)
}

func (c *CoreAudioCapture) Stop(ctx context.Context) error {
	c.mu.Lock()
	caCtx := c.caCtx
	cancel := c.cancel
	done := c.done
	c.cancel = nil
	c.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	if caCtx != nil {
		C.ca_capture_stop(caCtx)
	}
	if done == nil {
		return nil
	}

	waitCtx, waitCancel := context.WithTimeout(ctx, 2*time.Second)
	defer waitCancel()
	select {
	case err := <-done:
		return err
	case <-waitCtx.Done():
		return waitCtx.Err()
	}
}
