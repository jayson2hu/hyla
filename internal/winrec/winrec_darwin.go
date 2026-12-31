//go:build darwin && !ios

package winrec

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
	"unsafe"

	"github.com/ebitengine/purego"
	"github.com/ebitengine/purego/objc"

	"hyla/internal/sck"
)

const (
	formatAAC int64 = 0x61616320 // 'aac '

	avAuthNotDetermined int = 0
	avAuthAuthorized    int = 3

	writerStatusWriting int = 1
	writerStatusDone    int = 2
	writerStatusFailed  int = 3
)

var _ sck.StreamTarget = (*Recorder)(nil)

var (
	sckOnce sync.Once
	sckErr  error

	msgStartSession       func(obj objc.ID, s objc.SEL, t sck.CMTime)
	msgAppendSampleBuffer func(obj objc.ID, s objc.SEL, sb uintptr) bool
	msgAuthStatus         func(cls objc.ID, s objc.SEL, mediaType objc.ID) int
	msgRequestAuth        func(cls objc.ID, s objc.SEL, mediaType objc.ID, block objc.Block)

	avKeys = map[string]uintptr{}
)

func loadSCK() error {
	sckOnce.Do(func() {
		if err := sck.Load(); err != nil {
			sckErr = fmt.Errorf("winrec: %w", err)
			return
		}
		defer func() {
			if v := recover(); v != nil {
				sckErr = fmt.Errorf("winrec: AVFoundation init failed: %v", v)
			}
		}()
		av, err := sck.OpenLib("/System/Library/Frameworks/AVFoundation.framework/AVFoundation")
		if err != nil {
			panic(err)
		}

		msgSend := sck.MsgSend()
		purego.RegisterFunc(&msgStartSession, msgSend)
		purego.RegisterFunc(&msgAppendSampleBuffer, msgSend)
		purego.RegisterFunc(&msgAuthStatus, msgSend)
		purego.RegisterFunc(&msgRequestAuth, msgSend)

		for _, name := range []string{
			"AVFileTypeMPEG4", "AVMediaTypeVideo", "AVMediaTypeAudio",
			"AVVideoCodecKey", "AVVideoCodecTypeH264", "AVVideoWidthKey", "AVVideoHeightKey",
			"AVVideoCompressionPropertiesKey", "AVVideoAverageBitRateKey",
			"AVVideoExpectedSourceFrameRateKey", "AVVideoMaxKeyFrameIntervalKey",
			"AVVideoProfileLevelKey", "AVVideoProfileLevelH264HighAutoLevel",
			"AVVideoColorPropertiesKey", "AVVideoColorPrimariesKey", "AVVideoColorPrimaries_ITU_R_709_2",
			"AVVideoTransferFunctionKey", "AVVideoTransferFunction_ITU_R_709_2",
			"AVVideoYCbCrMatrixKey", "AVVideoYCbCrMatrix_ITU_R_709_2",
			"AVFormatIDKey", "AVSampleRateKey", "AVNumberOfChannelsKey", "AVEncoderBitRateKey",
		} {
			p, err := sck.LoadSymbolPtr(av, name)
			if err != nil {
				panic(err)
			}
			avKeys[name] = p
		}

		for _, cls := range []string{"AVAssetWriter", "AVAssetWriterInput"} {
			if sck.Class(cls) == 0 {
				panic("missing class " + cls)
			}
		}
	})
	return sckErr
}

func key(name string) objc.ID { return objc.ID(avKeys[name]) }

func supported() bool     { return loadSCK() == nil }
func hasPermission() bool { return loadSCK() == nil && sck.HasScreenPermission() }
func requestPermission() bool {
	return loadSCK() == nil && sck.RequestPermission()
}

func windowInfo(handle uintptr) (uint32, float64, error) {
	if err := loadSCK(); err != nil {
		return 0, 0, err
	}
	if handle == 0 {
		return 0, 0, errors.New("winrec: window handle is nil")
	}
	nsWin := objc.ID(handle)
	winNum := sck.MsgInt(nsWin, sck.Sel("windowNumber"))
	if winNum <= 0 {
		return 0, 0, fmt.Errorf("winrec: invalid window number %d", winNum)
	}
	scale := sck.MsgFloat64(nsWin, sck.Sel("backingScaleFactor"))
	if scale <= 0 {
		scale = 2.0
	}
	return uint32(winNum), scale, nil
}

func ensureMicAuthorized() bool {
	cls := sck.Class("AVCaptureDevice")
	if cls == 0 {
		return false
	}
	mediaAudio := key("AVMediaTypeAudio")
	status := msgAuthStatus(cls, sck.Sel("authorizationStatusForMediaType:"), mediaAudio)
	if status == avAuthAuthorized {
		return true
	}
	if status != avAuthNotDetermined {
		return false
	}
	ch := make(chan bool, 1)
	blk := objc.NewBlock(func(_ objc.Block, granted bool) {
		ch <- granted
	})
	defer blk.Release()
	msgRequestAuth(cls, sck.Sel("requestAccessForMediaType:completionHandler:"), mediaAudio, blk)
	select {
	case ok := <-ch:
		return ok
	case <-time.After(30 * time.Second):
		return false
	}
}

// Recorder captures a single macOS window via ScreenCaptureKit to an MP4 file.
type Recorder struct {
	mu sync.Mutex

	outPath   string
	startedAt time.Time
	onStop    func(error)

	stream      *sck.Stream
	audioStream *sck.Stream
	writer      objc.ID
	videoInput  objc.ID
	audioInput  objc.ID
	micInput    objc.ID

	hasMicActive bool

	sessionStarted bool
	firstPTS       sck.CMTime
	lastVideoPTS   sck.CMTime
	stopping       bool
	closed         bool

	stopOnce sync.Once
	stopPath string
	stopErr  error
}

func start(opts Options) (*Recorder, error) {
	if err := loadSCK(); err != nil {
		return nil, err
	}

	windowID := opts.WindowID
	scale := opts.Scale
	if windowID == 0 {
		if opts.WindowHandle == 0 {
			return nil, errors.New("winrec: window handle or ID is required")
		}
		var err error
		windowID, scale, err = windowInfo(opts.WindowHandle)
		if err != nil {
			return nil, err
		}
	}
	if scale <= 0 {
		scale = 2.0
	}

	if !hasPermission() {
		return nil, errors.New("winrec: screen recording permission is required")
	}

	outPath := opts.OutputPath
	if outPath == "" {
		outPath = DefaultOutputPath(time.Now())
	}
	if err := os.MkdirAll(filepath.Dir(outPath), 0o755); err != nil {
		return nil, fmt.Errorf("winrec: create output directory: %w", err)
	}
	_ = os.Remove(outPath)

	fps := opts.FPS
	if fps <= 0 {
		fps = 30
	}

	defer sck.EnterAutoreleasePool()()

	// One shareable-content query gives both the window to record and, when
	// system audio is on, the display its audio stream filters on.
	content, err := sck.FetchShareableContent(true, false, 10*time.Second)
	if err != nil {
		return nil, fmt.Errorf("winrec: %w", err)
	}
	defer sck.Send(content, "release")

	scWin, frame, err := findSCWindow(content, windowID)
	if err != nil {
		return nil, err
	}
	defer sck.Send(scWin, "release")

	width, height := videoDimensions(frame.Size.Width, frame.Size.Height, scale)
	bitrate := videoBitrate(width, height, fps)

	filter := sck.Send(sck.Send(sck.Class("SCContentFilter"), "alloc"), "initWithDesktopIndependentWindow:", scWin)
	if filter == 0 {
		return nil, errors.New("winrec: failed to create SCContentFilter")
	}
	defer sck.Send(filter, "release")

	cfg, err := sck.NewStreamConfiguration(sck.StreamConfig{
		Width: width, Height: height, FPS: fps, QueueDepth: 6, ShowCursor: opts.ShowCursor,
	})
	if err != nil {
		return nil, fmt.Errorf("winrec: %w", err)
	}
	defer sck.Send(cfg, "release")

	micAvailable := sck.MsgResponds(cfg, sck.Sel("respondsToSelector:"), sck.Sel("setCaptureMicrophone:"))
	micAuthorized := micAvailable && opts.WithMic && ensureMicAuthorized()
	systemAudio, microphone := audioTrackPlan(opts, micAvailable, micAuthorized)
	if microphone {
		sck.MsgSetBool(cfg, sck.Sel("setCaptureMicrophone:"), true)
	}

	r := &Recorder{outPath: outPath, startedAt: time.Now(), onStop: opts.OnStop}

	// System audio runs on its own stream, so start it before the writer: its
	// samples are dropped until the first video frame opens the writer session,
	// and a stream that cannot start leaves the recording without that track.
	if systemAudio {
		audioStream, err := newSystemAudioStream(content, r)
		if err != nil {
			systemAudio = false
		} else {
			r.audioStream = audioStream
			if err := audioStream.Start(10 * time.Second); err != nil {
				audioStream.Close()
				r.audioStream = nil
				systemAudio = false
			}
		}
	}

	url := sck.Send(sck.Class("NSURL"), "fileURLWithPath:", sck.NSString(outPath))
	var nserr objc.ID
	writer := sck.Send(sck.Send(sck.Class("AVAssetWriter"), "alloc"), "initWithURL:fileType:error:",
		url, key("AVFileTypeMPEG4"), unsafe.Pointer(&nserr))
	if writer == 0 {
		r.cleanupUnlocked()
		return nil, fmt.Errorf("winrec: AVAssetWriter init: %s", sck.DescribeNSError(nserr))
	}
	r.writer = writer
	sck.MsgSetBool(writer, sck.Sel("setShouldOptimizeForNetworkUse:"), true)

	videoSettings := sck.NSDict(
		key("AVVideoCodecKey"), key("AVVideoCodecTypeH264"),
		key("AVVideoWidthKey"), sck.NSInt(int64(width)),
		key("AVVideoHeightKey"), sck.NSInt(int64(height)),
		key("AVVideoColorPropertiesKey"), sck.NSDict(
			key("AVVideoColorPrimariesKey"), key("AVVideoColorPrimaries_ITU_R_709_2"),
			key("AVVideoTransferFunctionKey"), key("AVVideoTransferFunction_ITU_R_709_2"),
			key("AVVideoYCbCrMatrixKey"), key("AVVideoYCbCrMatrix_ITU_R_709_2"),
		),
		key("AVVideoCompressionPropertiesKey"), sck.NSDict(
			key("AVVideoAverageBitRateKey"), sck.NSInt(int64(bitrate)),
			key("AVVideoExpectedSourceFrameRateKey"), sck.NSInt(int64(fps)),
			key("AVVideoMaxKeyFrameIntervalKey"), sck.NSInt(int64(fps*2)),
			key("AVVideoProfileLevelKey"), key("AVVideoProfileLevelH264HighAutoLevel"),
		),
	)
	videoInput := sck.Send(sck.Class("AVAssetWriterInput"), "assetWriterInputWithMediaType:outputSettings:",
		key("AVMediaTypeVideo"), videoSettings)
	if videoInput == 0 {
		r.cleanupUnlocked()
		return nil, errors.New("winrec: failed to create video AVAssetWriterInput")
	}
	sck.Send(videoInput, "retain")
	sck.MsgSetBool(videoInput, sck.Sel("setExpectsMediaDataInRealTime:"), true)
	if !sck.MsgBoolWithArg(writer, sck.Sel("canAddInput:"), videoInput) {
		sck.Send(videoInput, "release")
		r.cleanupUnlocked()
		return nil, errors.New("winrec: cannot add video input to AVAssetWriter")
	}
	sck.Send(writer, "addInput:", videoInput)
	r.videoInput = videoInput

	if systemAudio {
		if r.audioInput = newAudioInput(writer); r.audioInput == 0 {
			// Nothing will read the stream's samples: stop capturing them.
			r.audioStream.Close()
			r.audioStream = nil
			systemAudio = false
		}
	}
	if microphone {
		if r.micInput = newAudioInput(writer); r.micInput == 0 {
			microphone = false
		}
	}
	r.hasMicActive = microphone

	if !sck.MsgBool(writer, sck.Sel("startWriting")) {
		errMsg := sck.DescribeNSError(sck.Send(writer, "error"))
		r.cleanupUnlocked()
		_ = os.Remove(outPath)
		return nil, fmt.Errorf("winrec: startWriting failed: %s", errMsg)
	}

	stream, err := sck.NewStream(filter, cfg, "HylaSCStreamOutput", "sh.hyla.winrec", r)
	if err != nil {
		r.cleanupUnlocked()
		_ = os.Remove(outPath)
		return nil, fmt.Errorf("winrec: %w", err)
	}
	r.stream = stream

	if err := stream.AddOutput(sck.OutputTypeScreen); err != nil {
		r.cleanupUnlocked()
		_ = os.Remove(outPath)
		return nil, fmt.Errorf("winrec: add screen output: %w", err)
	}
	if r.micInput != 0 {
		if err := stream.AddOutput(sck.OutputTypeMicrophone); err != nil {
			// The microphone is optional: keep recording without it.
			sck.Send(r.micInput, "release")
			r.micInput = 0
			r.hasMicActive = false
		}
	}

	if err := stream.Start(10 * time.Second); err != nil {
		r.cleanupUnlocked()
		_ = os.Remove(outPath)
		return nil, fmt.Errorf("winrec: startCapture: %w", err)
	}

	r.startedAt = time.Now()
	return r, nil
}

func findSCWindow(content objc.ID, windowID uint32) (objc.ID, sck.CGRect, error) {
	windows := sck.Send(content, "windows")
	count := sck.MsgUint(windows, sck.Sel("count"))
	for i := range count {
		w := sck.Send(windows, "objectAtIndex:", i)
		if uint32(sck.MsgUint(w, sck.Sel("windowID"))) == windowID {
			sck.Send(w, "retain")
			frame := sck.MsgRect(w, sck.Sel("frame"))
			return w, frame, nil
		}
	}
	return 0, sck.CGRect{}, fmt.Errorf("winrec: window %d not found in shareable content", windowID)
}

func (r *Recorder) StreamSample(sb uintptr, outputType int64) { r.handleSample(sb, outputType) }
func (r *Recorder) StreamStopped(nserr objc.ID)               { r.handleStreamStopped(nserr) }

func (r *Recorder) handleSample(sb uintptr, outputType int64) {
	if sb == 0 || !sck.SampleBufferIsValid(sb) || !sck.SampleBufferDataIsReady(sb) {
		return
	}
	defer sck.EnterAutoreleasePool()()

	r.mu.Lock()
	defer r.mu.Unlock()
	if r.stopping || r.closed || r.writer == 0 {
		return
	}

	switch outputType {
	case sck.OutputTypeScreen:
		if r.videoInput == 0 || sck.SampleBufferGetImageBuf(sb) == 0 {
			return
		}
		if status, ok := sck.SampleFrameStatus(sb); ok && status != sck.FrameStatusComplete {
			return
		}
		pts := sck.SampleBufferGetPTS(sb)
		if pts.Flags&sck.CMTimeValid == 0 {
			return
		}
		if !r.sessionStarted {
			msgStartSession(r.writer, sck.Sel("startSessionAtSourceTime:"), pts)
			r.sessionStarted = true
			r.firstPTS = pts
			r.lastVideoPTS = pts
		} else if sck.CMTimeCompare(pts, r.lastVideoPTS) <= 0 {
			return
		}
		if sck.MsgBool(r.videoInput, sck.Sel("isReadyForMoreMediaData")) {
			if msgAppendSampleBuffer(r.videoInput, sck.Sel("appendSampleBuffer:"), sb) {
				r.lastVideoPTS = pts
			}
		}

	case sck.OutputTypeAudio, sck.OutputTypeMicrophone:
		input := r.audioInput
		if outputType == sck.OutputTypeMicrophone {
			input = r.micInput
		}
		if input == 0 || !r.sessionStarted {
			return
		}
		pts := sck.SampleBufferGetPTS(sb)
		if pts.Flags&sck.CMTimeValid == 0 || sck.CMTimeCompare(pts, r.firstPTS) < 0 {
			return
		}
		if sck.MsgBool(input, sck.Sel("isReadyForMoreMediaData")) {
			_ = msgAppendSampleBuffer(input, sck.Sel("appendSampleBuffer:"), sb)
		}
	}
}

func (r *Recorder) handleStreamStopped(nserr objc.ID) {
	var err error
	if nserr != 0 {
		err = errors.New(sck.DescribeNSError(nserr))
	}
	r.mu.Lock()
	alreadyStopping := r.stopping || r.closed
	onStop := r.onStop
	r.mu.Unlock()
	if alreadyStopping {
		return
	}
	go func() {
		_, stopErr := r.Stop()
		if onStop != nil {
			if err != nil {
				onStop(err)
			} else {
				onStop(stopErr)
			}
		}
	}()
}

func (r *Recorder) stop() (string, error) {
	r.stopOnce.Do(func() {
		defer sck.EnterAutoreleasePool()()

		r.mu.Lock()
		r.stopping = true
		stream := r.stream
		audioStream := r.audioStream
		r.stream = nil
		r.audioStream = nil
		r.mu.Unlock()

		if stream != nil {
			stream.Close()
		}
		if audioStream != nil {
			audioStream.Close()
		}

		r.mu.Lock()
		defer r.mu.Unlock()
		r.closed = true

		var finishErr error
		if r.writer != 0 {
			if r.sessionStarted {
				if r.videoInput != 0 {
					sck.Send(r.videoInput, "markAsFinished")
				}
				if r.audioInput != 0 {
					sck.Send(r.audioInput, "markAsFinished")
				}
				if r.micInput != 0 {
					sck.Send(r.micInput, "markAsFinished")
				}
				doneCh := make(chan struct{})
				finBlk := objc.NewBlock(func(_ objc.Block) {
					close(doneCh)
				})
				sck.Send(r.writer, "finishWritingWithCompletionHandler:", finBlk)
				select {
				case <-doneCh:
				case <-time.After(10 * time.Second):
					finishErr = errors.New("winrec: timed out finalizing MP4")
				}
				finBlk.Release()
				if finishErr == nil && sck.MsgInt(r.writer, sck.Sel("status")) != writerStatusDone {
					finishErr = fmt.Errorf("winrec: finishWriting: %s", sck.DescribeNSError(sck.Send(r.writer, "error")))
				}
			} else {
				if sck.MsgInt(r.writer, sck.Sel("status")) == writerStatusWriting {
					sck.Send(r.writer, "cancelWriting")
				}
				_ = os.Remove(r.outPath)
				finishErr = errors.New("winrec: no video frames captured")
			}
		}

		r.releaseObjCLocked()
		r.stopPath = r.outPath
		r.stopErr = finishErr
	})
	return r.stopPath, r.stopErr
}

func (r *Recorder) cleanupUnlocked() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.stopping = true
	r.closed = true
	if r.writer != 0 && sck.MsgInt(r.writer, sck.Sel("status")) == writerStatusWriting {
		sck.Send(r.writer, "cancelWriting")
	}
	r.releaseObjCLocked()
}

func (r *Recorder) releaseObjCLocked() {
	if r.stream != nil {
		r.stream.Close()
		r.stream = nil
	}
	if r.audioStream != nil {
		r.audioStream.Close()
		r.audioStream = nil
	}
	for _, o := range []*objc.ID{&r.audioInput, &r.micInput, &r.videoInput, &r.writer} {
		if *o != 0 {
			sck.Send(*o, "release")
			*o = 0
		}
	}
}

func (r *Recorder) outputPath() string     { return r.outPath }
func (r *Recorder) elapsed() time.Duration { return time.Since(r.startedAt) }
func (r *Recorder) hasMic() bool           { return r.hasMicActive }

// audioTrackPlan reports which audio tracks a recording writes. System audio
// needs ScreenCaptureKit's capturesAudio (macOS 13). The microphone needs
// macOS 15's captureMicrophone and the user's microphone permission; without
// either, the recording keeps the system audio track alone.
func audioTrackPlan(opts Options, micAvailable, micAuthorized bool) (systemAudio, microphone bool) {
	return opts.WithAudio, opts.WithMic && micAvailable && micAuthorized
}

// systemAudioTarget drops the screen samples of the audio-only stream, which
// exists for its audio, and forwards the rest to the recorder.
type systemAudioTarget struct{ rec *Recorder }

func (t systemAudioTarget) StreamSample(sb uintptr, outputType int64) {
	if outputType == sck.OutputTypeAudio {
		t.rec.handleSample(sb, outputType)
	}
}

func (t systemAudioTarget) StreamStopped(nserr objc.ID) { t.rec.handleStreamStopped(nserr) }

// newSystemAudioStream creates, but does not start, a stream that captures the
// machine's audio. It runs through a display filter with a tiny video output,
// because ScreenCaptureKit filters a window's audio by the window's own
// application and drops audio other processes play, such as a web view's.
func newSystemAudioStream(content objc.ID, rec *Recorder) (*sck.Stream, error) {
	displays := sck.Send(content, "displays")
	if sck.MsgUint(displays, sck.Sel("count")) == 0 {
		return nil, errors.New("winrec: no display available for system audio")
	}
	display := sck.Send(displays, "objectAtIndex:", 0)
	empty := sck.Send(sck.Class("NSArray"), "array")
	filter := sck.Send(sck.Send(sck.Class("SCContentFilter"), "alloc"), "initWithDisplay:excludingWindows:", display, empty)
	if filter == 0 {
		return nil, errors.New("winrec: failed to create system audio SCContentFilter")
	}
	defer sck.Send(filter, "release")

	cfg, err := sck.NewStreamConfiguration(systemAudioCaptureConfig())
	if err != nil {
		return nil, fmt.Errorf("winrec: %w", err)
	}
	defer sck.Send(cfg, "release")
	if !sck.MsgResponds(cfg, sck.Sel("respondsToSelector:"), sck.Sel("setCapturesAudio:")) {
		return nil, errors.New("winrec: system audio needs macOS 13 or later")
	}
	sck.MsgSetBool(cfg, sck.Sel("setCapturesAudio:"), true)
	sck.MsgSetInt(cfg, sck.Sel("setSampleRate:"), 48000)
	sck.MsgSetInt(cfg, sck.Sel("setChannelCount:"), 2)
	sck.MsgSetBool(cfg, sck.Sel("setExcludesCurrentProcessAudio:"), false)

	stream, err := sck.NewStream(filter, cfg, "HylaSCAudioStreamOutput", "sh.hyla.winrec.audio", systemAudioTarget{rec: rec})
	if err != nil {
		return nil, fmt.Errorf("winrec: %w", err)
	}
	// Every stream takes a screen output, which at this size and rate costs
	// nothing; systemAudioTarget drops the frames it delivers.
	if err := stream.AddOutput(sck.OutputTypeScreen); err != nil {
		stream.Close()
		return nil, fmt.Errorf("winrec: add audio stream output: %w", err)
	}
	if err := stream.AddOutput(sck.OutputTypeAudio); err != nil {
		stream.Close()
		return nil, fmt.Errorf("winrec: add audio output: %w", err)
	}
	return stream, nil
}

// systemAudioCaptureConfig keeps the video output of the audio-only stream as
// small and as rare as ScreenCaptureKit allows, because only its audio is kept.
func systemAudioCaptureConfig() sck.StreamConfig {
	return sck.StreamConfig{Width: 2, Height: 2, FPS: 1, QueueDepth: 1}
}

// newAudioInput adds one AAC audio track to writer and returns it, or 0 when
// the writer cannot take another one.
func newAudioInput(writer objc.ID) objc.ID {
	settings := sck.NSDict(
		key("AVFormatIDKey"), sck.NSInt(formatAAC),
		key("AVSampleRateKey"), sck.NSInt(48000),
		key("AVNumberOfChannelsKey"), sck.NSInt(2),
		key("AVEncoderBitRateKey"), sck.NSInt(128000),
	)
	input := sck.Send(sck.Class("AVAssetWriterInput"), "assetWriterInputWithMediaType:outputSettings:",
		key("AVMediaTypeAudio"), settings)
	if input == 0 {
		return 0
	}
	sck.Send(input, "retain")
	sck.MsgSetBool(input, sck.Sel("setExpectsMediaDataInRealTime:"), true)
	if !sck.MsgBoolWithArg(writer, sck.Sel("canAddInput:"), input) {
		sck.Send(input, "release")
		return 0
	}
	sck.Send(writer, "addInput:", input)
	return input
}
