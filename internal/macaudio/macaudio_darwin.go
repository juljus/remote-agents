// Package macaudio records from the Mac's microphone and plays to its
// speaker, both at once with the speaker's sound cancelled out of the
// microphone's, as a call needs.
package macaudio

/*
#cgo CFLAGS: -x objective-c -fobjc-arc -mmacosx-version-min=14.0
#cgo LDFLAGS: -framework Foundation -framework AVFoundation -framework AudioToolbox -framework CoreAudio
#import <AVFoundation/AVFoundation.h>
#import <CoreAudio/CoreAudio.h>
#include <stdatomic.h>
#include <stdlib.h>
#include <string.h>
#include <unistd.h>

static AVAudioEngine *engine;
static AVAudioPlayerNode *player;
static AVAudioFormat *wire; // mono float at the wire's rate
static atomic_long queued; // frames scheduled on player and not yet played
static id observer;

// Setting an engine up takes longer than opening the microphone, so one for
// dictation is kept set up. Until it starts, the microphone stays closed.
static AVAudioEngine *dictation;
static AVAudioConverter *dictationConverter;
static AudioDeviceID dictationDevice; // the microphone it was set up for
static double dictationRate;

static char *describe(const char *what, NSError *e) {
	return strdup([NSString stringWithFormat:@"%s: %@", what, e.localizedDescription ?: @"no reason given"].UTF8String);
}

static void stopEngine(void) {
	if (engine == nil) {
		return;
	}
	[[NSNotificationCenter defaultCenter] removeObserver:observer];
	observer = nil;
	[player stop];
	[engine stop];
	player = nil;
	engine = nil;
}

static AudioDeviceID defaultMicrophone(void) {
	AudioDeviceID device = kAudioObjectUnknown;
	UInt32 size = sizeof device;
	AudioObjectPropertyAddress what = {kAudioHardwarePropertyDefaultInputDevice, kAudioObjectPropertyScopeGlobal, kAudioObjectPropertyElementMain};
	AudioObjectGetPropertyData(kAudioObjectSystemObject, &what, 0, NULL, &size, &device);
	return device;
}

static double sampleRate(AudioDeviceID device) {
	Float64 rate = 0;
	UInt32 size = sizeof rate;
	AudioObjectPropertyAddress what = {kAudioDevicePropertyNominalSampleRate, kAudioObjectPropertyScopeGlobal, kAudioObjectPropertyElementMain};
	AudioObjectGetPropertyData(device, &what, 0, NULL, &size, &rate);
	return rate;
}

// Waits for the user when macOS has not asked them yet.
static bool mayRecord(void) {
	switch ([AVCaptureDevice authorizationStatusForMediaType:AVMediaTypeAudio]) {
	case AVAuthorizationStatusAuthorized:
		return true;
	case AVAuthorizationStatusNotDetermined: {
		dispatch_semaphore_t done = dispatch_semaphore_create(0);
		__block BOOL yes = NO;
		[AVCaptureDevice requestAccessForMediaType:AVMediaTypeAudio completionHandler:^(BOOL granted) {
			yes = granted;
			dispatch_semaphore_signal(done);
		}];
		dispatch_semaphore_wait(done, DISPATCH_TIME_FOREVER);
		return yes;
	}
	default:
		return false;
	}
}

// Sends the first channel of what e's microphone hears to fd, which does not
// block: sound nobody takes in time is dropped. A sink node hears each few
// milliseconds as they come, where a tap gathers a tenth of a second first.
static char *connectMicrophone(AVAudioEngine *e, int fd, AVAudioConverter **used) {
	AVAudioInputNode *input = e.inputNode;
	AVAudioFormat *from = [input outputFormatForBus:0];
	if (from.sampleRate == 0 || from.channelCount == 0) {
		return strdup("no microphone found");
	}
	AVAudioFormat *mono = [[AVAudioFormat alloc] initWithCommonFormat:AVAudioPCMFormatFloat32 sampleRate:from.sampleRate channels:1 interleaved:NO];
	AVAudioFormat *to = [[AVAudioFormat alloc] initWithCommonFormat:AVAudioPCMFormatInt16 sampleRate:wire.sampleRate channels:1 interleaved:YES];
	AVAudioConverter *converter = [[AVAudioConverter alloc] initFromFormat:mono toFormat:to];
	if (converter == nil) {
		return strdup("the microphone's format cannot be converted");
	}
	// One render never brings more than this; the block runs on the audio thread, so it allocates no buffers.
	AVAudioFrameCount most = 8192;
	AVAudioPCMBuffer *one = [[AVAudioPCMBuffer alloc] initWithPCMFormat:mono frameCapacity:most];
	AVAudioPCMBuffer *out = [[AVAudioPCMBuffer alloc] initWithPCMFormat:to frameCapacity:(AVAudioFrameCount)(most * to.sampleRate / from.sampleRate) + 64];
	AVAudioSinkNode *sink = [[AVAudioSinkNode alloc] initWithReceiverBlock:^OSStatus(const AudioTimeStamp *when, AVAudioFrameCount frames, const AudioBufferList *heard) {
		if (heard->mNumberBuffers == 0 || heard->mBuffers[0].mData == NULL || frames > most) {
			return noErr;
		}
		one.frameLength = frames;
		const float *src = heard->mBuffers[0].mData;
		UInt32 stride = heard->mBuffers[0].mNumberChannels;
		for (AVAudioFrameCount i = 0; i < frames; i++) {
			one.floatChannelData[0][i] = src[i * stride];
		}
		out.frameLength = 0;
		__block BOOL given = NO;
		[converter convertToBuffer:out error:nil withInputFromBlock:^AVAudioBuffer *(AVAudioPacketCount count, AVAudioConverterInputStatus *status) {
			*status = given ? AVAudioConverterInputStatus_NoDataNow : AVAudioConverterInputStatus_HaveData;
			AVAudioBuffer *next = given ? nil : one;
			given = YES;
			return next;
		}];
		if (out.frameLength > 0) {
			(void)write(fd, out.int16ChannelData[0], out.frameLength * sizeof(int16_t));
		}
		return noErr;
	}];
	[e attachNode:sink];
	[e connect:input to:sink format:from];
	*used = converter;
	return NULL;
}

// Has dictation set up for the microphone in use now. Returns NULL or why not.
static char *setUpDictation(int micFd) {
	AudioDeviceID device = defaultMicrophone();
	double rate = sampleRate(device);
	if (dictation != nil && device == dictationDevice && rate == dictationRate) {
		return NULL;
	}
	AVAudioEngine *e = [[AVAudioEngine alloc] init];
	AVAudioConverter *converter = nil;
	char *err = connectMicrophone(e, micFd, &converter);
	if (err != NULL) {
		dictation = nil;
		return err;
	}
	[e prepare];
	dictation = e;
	dictationConverter = converter;
	dictationDevice = device;
	dictationRate = rate;
	return NULL;
}

// The sound devices changed under it.
static void forgetDictation(void) { dictation = nil; }

// Sets dictation up ahead of its use, without asking the user for anything.
static void getReady(double rate, int micFd) {
	@autoreleasepool {
		if ([AVCaptureDevice authorizationStatusForMediaType:AVMediaTypeAudio] != AVAuthorizationStatusAuthorized) {
			return;
		}
		wire = [[AVAudioFormat alloc] initStandardFormatWithSampleRate:rate channels:1];
		// What is wrong is told once the microphone is to open.
		free(setUpDictation(micFd));
	}
}

static void watchDevices(int changedFd) {
	AVAudioEngine *current = engine;
	observer = [[NSNotificationCenter defaultCenter] addObserverForName:AVAudioEngineConfigurationChangeNotification object:current queue:nil usingBlock:^(NSNotification *n) {
		if (!current.isRunning) {
			(void)write(changedFd, "c", 1);
		}
	}];
}

// Records to micFd and plays as told, replacing what ran before. A byte goes
// to changedFd when the sound devices change under it. Returns NULL or why
// not, which the caller frees.
static char *configure(bool record, bool play, double rate, int micFd, int changedFd) {
	@autoreleasepool {
		stopEngine();
		if (!record && !play) {
			return NULL;
		}
		if (record && !mayRecord()) {
			return strdup("macOS denies this terminal the microphone; allow it in System Settings > Privacy & Security > Microphone");
		}
		wire = [[AVAudioFormat alloc] initStandardFormatWithSampleRate:rate channels:1];
		NSError *e = nil;
		char *err = NULL;
		if (record && !play) {
			if ((err = setUpDictation(micFd)) != NULL) {
				return err;
			}
			[dictationConverter reset];
			if (![dictation startAndReturnError:&e]) {
				// What was set up may have gone stale, as over a sleep of the Mac.
				dictation = nil;
				if ((err = setUpDictation(micFd)) != NULL) {
					return err;
				}
				if (![dictation startAndReturnError:&e]) {
					dictation = nil;
					return describe("the microphone could not open", e);
				}
			}
			engine = dictation;
			watchDevices(changedFd);
			return NULL;
		}
		engine = [[AVAudioEngine alloc] init];
		if (record && play) {
			// The unit that cancels the echo is the output's too, which must exist first.
			(void)engine.outputNode;
			if (![engine.inputNode setVoiceProcessingEnabled:YES error:&e]) {
				err = describe("echo cancellation", e);
				stopEngine();
				return err;
			}
			AVAudioVoiceProcessingOtherAudioDuckingConfiguration duck = {.enableAdvancedDucking = false, .duckingLevel = AVAudioVoiceProcessingOtherAudioDuckingLevelMin};
			engine.inputNode.voiceProcessingOtherAudioDuckingConfiguration = duck;
		}
		if (play) {
			player = [[AVAudioPlayerNode alloc] init];
			[engine attachNode:player];
			[engine connect:player to:engine.mainMixerNode format:wire];
			if (record) {
				// Echo cancellation runs both directions in one unit, at its own
				// format, which the engine does not pick by itself.
				[engine connect:engine.mainMixerNode to:engine.outputNode format:[[AVAudioFormat alloc] initStandardFormatWithSampleRate:[engine.inputNode outputFormatForBus:0].sampleRate channels:1]];
			}
		}
		AVAudioConverter *converter = nil;
		if (record && (err = connectMicrophone(engine, micFd, &converter)) != NULL) {
			stopEngine();
			return err;
		}
		[engine prepare];
		if (![engine startAndReturnError:&e]) {
			err = describe(record ? "the microphone could not open" : "the speaker could not open", e);
			stopEngine();
			return err;
		}
		watchDevices(changedFd);
		atomic_store(&queued, 0);
		[player play];
		return NULL;
	}
}

static void schedule(const int16_t *pcm, long frames) {
	AVAudioPCMBuffer *b = [[AVAudioPCMBuffer alloc] initWithPCMFormat:wire frameCapacity:(AVAudioFrameCount)frames];
	b.frameLength = (AVAudioFrameCount)frames;
	for (long i = 0; i < frames; i++) {
		b.floatChannelData[0][i] = pcm == NULL ? 0 : pcm[i] / 32768.0f;
	}
	atomic_fetch_add(&queued, frames);
	[player scheduleBuffer:b completionHandler:^{ atomic_fetch_sub(&queued, frames); }];
}

// Plays pcm after what is queued. Once the queue ran dry a short silence goes
// first, so the network's jitter does not chop the sound; sound that would
// come over maxFrames late is dropped.
static void playPCM(const int16_t *pcm, long frames, long leadFrames, long maxFrames) {
	@autoreleasepool {
		if (player == nil || atomic_load(&queued) > maxFrames) {
			return;
		}
		if (atomic_load(&queued) <= 0) {
			schedule(NULL, leadFrames);
		}
		schedule(pcm, frames);
	}
}
*/
import "C"

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"unsafe"

	"golang.org/x/sys/unix"

	"remote-agents/internal/sound"
)

// lead and backlog bound the delay of what plays, in frames: 60 ms to ride
// out jitter, and at most half a second.
const (
	lead    = sound.Rate * 60 / 1000
	backlog = sound.Rate / 2
)

// pipe returns a pipe whose write end, as a plain descriptor, does not block.
func pipe() (*os.File, int, error) {
	var p [2]int
	if err := unix.Pipe(p[:]); err != nil {
		return nil, 0, fmt.Errorf("making a pipe: %w", err)
	}
	unix.CloseOnExec(p[0])
	unix.CloseOnExec(p[1])
	if err := unix.SetNonblock(p[1], true); err != nil {
		return nil, 0, err
	}
	return os.NewFile(uintptr(p[0]), "audio"), p[1], nil
}

// Serve is the audio helper, which is told to do nothing to have it get
// ready: it records and plays as the Configure frames on
// in say, plays in's Audio, and sends what it hears and what goes wrong to
// out, until in ends.
func Serve(in io.Reader, out io.Writer) error {
	w := sound.NewWriter(out)
	mic, micFd, err := pipe()
	if err != nil {
		return err
	}
	changed, changedFd, err := pipe()
	if err != nil {
		return err
	}
	fail := make(chan error, 3)
	go func() { fail <- sound.Pump(w, mic) }()
	changes := make(chan struct{})
	go func() {
		b := make([]byte, 16)
		for {
			if _, err := changed.Read(b); err != nil {
				fail <- err
				return
			}
			changes <- struct{}{}
		}
	}()
	frames := make(chan sound.Frame, 64)
	go func() {
		r := bufio.NewReader(in)
		for {
			f, err := sound.Read(r)
			if err != nil {
				fail <- err
				return
			}
			if f.Kind != sound.Audio {
				frames <- f
				continue
			}
			// While macOS asks the user for the microphone nothing plays, and
			// the sound is dropped rather than hold up its sender.
			select {
			case frames <- f:
			default:
			}
		}
	}()
	var state sound.State
	configure := func() error {
		if cerr := C.configure(C.bool(state.Record), C.bool(state.Play), sound.Rate, C.int(micFd), C.int(changedFd)); cerr != nil {
			defer C.free(unsafe.Pointer(cerr))
			return w.Write(sound.Frame{Kind: sound.Problem, Payload: []byte(C.GoString(cerr))})
		}
		if state == (sound.State{}) {
			C.getReady(sound.Rate, C.int(micFd))
		}
		return nil
	}
	for {
		select {
		case err := <-fail:
			C.configure(false, false, sound.Rate, 0, 0)
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		case <-changes:
			C.forgetDictation()
			if err := configure(); err != nil {
				return err
			}
		case f := <-frames:
			switch f.Kind {
			case sound.Configure:
				if state, err = f.State(); err != nil {
					return err
				}
				if err := configure(); err != nil {
					return err
				}
			case sound.Audio:
				if n := len(f.Payload) / 2; n > 0 {
					C.playPCM((*C.int16_t)(unsafe.Pointer(&f.Payload[0])), C.long(n), lead, backlog)
				}
			default:
				return fmt.Errorf("unexpected frame %q", f.Kind)
			}
		}
	}
}
