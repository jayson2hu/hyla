//go:build darwin && !ios

package winrec

import (
	"sync"
	"testing"
	"time"

	"github.com/ebitengine/purego"

	"hyla/internal/sck"
)

func TestDarwinScreenCaptureKitLoad(t *testing.T) {
	if err := loadSCK(); err != nil {
		t.Fatalf("loadSCK failed: %v", err)
	}
	if !Supported() {
		t.Fatal("expected Supported() == true on darwin")
	}
	_ = HasPermission()
	if _, _, err := WindowInfo(0); err == nil {
		t.Fatal("expected WindowInfo(0) to return an error")
	}
}

func TestDarwinAutoreleasePoolPinsOSThread(t *testing.T) {
	if err := loadSCK(); err != nil {
		t.Fatalf("loadSCK failed: %v", err)
	}
	sysLib, err := purego.Dlopen("/usr/lib/libSystem.B.dylib", purego.RTLD_GLOBAL|purego.RTLD_NOW)
	if err != nil {
		t.Fatalf("dlopen libSystem failed: %v", err)
	}
	var pthreadSelf func() uintptr
	purego.RegisterLibFunc(&pthreadSelf, sysLib, "pthread_self")

	const workers = 16
	var wg sync.WaitGroup
	wg.Add(workers)
	for range workers {
		go func() {
			defer wg.Done()
			defer sck.EnterAutoreleasePool()()

			tidBefore := pthreadSelf()
			_ = sck.NSDict(sck.NSString("winrec-pool-test"), sck.NSInt(42))

			done := make(chan struct{})
			go func() {
				time.Sleep(time.Millisecond)
				close(done)
			}()
			<-done

			if tidAfter := pthreadSelf(); tidAfter != tidBefore {
				t.Errorf("OS thread changed inside autorelease pool: before=%#x after=%#x", tidBefore, tidAfter)
			}
		}()
	}
	wg.Wait()
}

func TestAudioTrackPlan(t *testing.T) {
	tests := []struct {
		name                            string
		opts                            Options
		micAvailable, micAuthorized     bool
		wantSystemAudio, wantMicrophone bool
	}{
		{
			name:         "system audio and a permitted microphone",
			opts:         Options{WithAudio: true, WithMic: true},
			micAvailable: true, micAuthorized: true,
			wantSystemAudio: true, wantMicrophone: true,
		},
		{
			name:         "a denied microphone keeps system audio",
			opts:         Options{WithAudio: true, WithMic: true},
			micAvailable: true, micAuthorized: false,
			wantSystemAudio: true, wantMicrophone: false,
		},
		{
			name:         "no microphone capture before macOS 15",
			opts:         Options{WithAudio: true, WithMic: true},
			micAvailable: false, micAuthorized: false,
			wantSystemAudio: true, wantMicrophone: false,
		},
		{
			name:         "system audio alone",
			opts:         Options{WithAudio: true},
			micAvailable: true, micAuthorized: true,
			wantSystemAudio: true, wantMicrophone: false,
		},
		{
			name:         "the microphone alone",
			opts:         Options{WithMic: true},
			micAvailable: true, micAuthorized: true,
			wantSystemAudio: false, wantMicrophone: true,
		},
		{
			name:         "no audio at all",
			opts:         Options{},
			micAvailable: true, micAuthorized: true,
			wantSystemAudio: false, wantMicrophone: false,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			systemAudio, microphone := audioTrackPlan(tc.opts, tc.micAvailable, tc.micAuthorized)
			if systemAudio != tc.wantSystemAudio || microphone != tc.wantMicrophone {
				t.Fatalf("audioTrackPlan(%+v, %v, %v) = (%v, %v), want (%v, %v)",
					tc.opts, tc.micAvailable, tc.micAuthorized, systemAudio, microphone,
					tc.wantSystemAudio, tc.wantMicrophone)
			}
		})
	}
}

// TestSystemAudioCaptureConfig keeps the video output of the audio-only stream
// out of the way: it must be valid, and too small to cost anything.
func TestSystemAudioCaptureConfig(t *testing.T) {
	cfg := systemAudioCaptureConfig()
	if cfg.Width < 2 || cfg.Height < 2 {
		t.Fatalf("system audio video output = %dx%d, want at least 2x2", cfg.Width, cfg.Height)
	}
	if cfg.Width > 64 || cfg.Height > 64 {
		t.Fatalf("system audio video output = %dx%d, want at most 64x64", cfg.Width, cfg.Height)
	}
	if cfg.FPS < 1 || cfg.FPS > 5 {
		t.Fatalf("system audio frame rate = %d, want 1..5", cfg.FPS)
	}
}
