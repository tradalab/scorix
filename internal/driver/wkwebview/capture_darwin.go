//go:build darwin && !ios

package wkwebview

import (
	"context"
	"errors"
	"sync"
	"time"
	"unsafe"

	"github.com/ebitengine/purego/objc"

	"github.com/tradalab/scorix/internal/mac"
)

const (
	nsBitmapImageFileTypePNG uint64 = 4
	snapshotGiveUp                  = 30 * time.Second
)

type snapshotResult struct {
	png []byte
	err error
}

// One shared completion block serves every snapshot, so requests are taken one
// at a time and a completion is matched to the request by order: WebKit answers
// takeSnapshot calls in the order they were made.
var (
	snapshotSem = make(chan struct{}, 1) // one snapshot in flight; taken with the caller's ctx

	snapshotChMu sync.Mutex
	snapshotCh   chan snapshotResult
	// Completions still owed to requests that gave up waiting. The next ones to
	// arrive are theirs and are dropped, rather than handed to a later Capture -
	// possibly of another window.
	snapshotStale int
	// snapshotSent: takeSnapshot was actually sent for the current snapshotCh, so
	// giving up on it leaves a completion owed. Without it, a request abandoned
	// before its main-queue work ran counted a completion that never came, and
	// every later Capture lost its result to that count.
	snapshotSent bool

	snapshotOnce    sync.Once
	snapshotBlock   uintptr
	snapshotInitErr error
)

func snapshotHandler() (uintptr, error) {
	snapshotOnce.Do(func() {
		// void (^)(NSImage *, NSError *)
		snapshotBlock, snapshotInitErr = mac.NewBlock(func(_ uintptr, image, nsErr objc.ID) {
			r := snapshotResult{err: errors.New("wkwebview: snapshot callback failed")}
			// Deliver whatever happened, a panic included: a lost result leaves
			// the caller waiting out the whole timeout.
			defer deliverSnapshot(&r)
			defer recoverCB("takeSnapshot completion")
			switch {
			case nsErr != 0:
				r = snapshotResult{err: errors.New("wkwebview: snapshot failed: " + nsStringToGo(nsErr.Send(sel("localizedDescription"))))}
			case image == 0:
				r = snapshotResult{err: errors.New("wkwebview: snapshot returned no image")}
			default:
				png, err := imagePNG(image)
				r = snapshotResult{png: png, err: err}
			}
		}, "v@?@@")
	})
	return snapshotBlock, snapshotInitErr
}

func deliverSnapshot(r *snapshotResult) {
	snapshotChMu.Lock()
	if snapshotStale > 0 {
		snapshotStale--
		snapshotChMu.Unlock()
		return
	}
	ch := snapshotCh
	snapshotCh = nil
	snapshotChMu.Unlock()
	if ch != nil {
		ch <- *r
	}
}

// giveUp marks the request behind ch as abandoned. A completion still owed to it
// will arrive later and must be dropped.
func giveUp(ch chan snapshotResult) {
	snapshotChMu.Lock()
	defer snapshotChMu.Unlock()
	if snapshotCh == ch {
		snapshotCh = nil
		if snapshotSent {
			snapshotStale++
		}
	}
}

func imagePNG(image objc.ID) ([]byte, error) {
	tiff := image.Send(sel("TIFFRepresentation"))
	if tiff == 0 {
		return nil, errors.New("wkwebview: snapshot has no bitmap")
	}
	rep := objc.ID(cls("NSBitmapImageRep")).Send(sel("imageRepWithData:"), tiff)
	if rep == 0 {
		return nil, errors.New("wkwebview: snapshot bitmap is unreadable")
	}
	props := objc.ID(cls("NSDictionary")).Send(sel("dictionary"))
	data := rep.Send(sel("representationUsingType:properties:"), nsBitmapImageFileTypePNG, props)
	if data == 0 {
		return nil, errors.New("wkwebview: PNG encoding failed")
	}
	n := mac.Send[uint64](data, sel("length"))
	p := mac.Send[uintptr](data, sel("bytes"))
	if n == 0 || p == 0 {
		return nil, errors.New("wkwebview: PNG encoding came back empty")
	}
	return append([]byte(nil), unsafe.Slice((*byte)(unsafe.Pointer(p)), n)...), nil
}

func (v *view) Capture(ctx context.Context) ([]byte, error) {
	block, err := snapshotHandler()
	if err != nil {
		return nil, err
	}
	select {
	case snapshotSem <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	ch := make(chan snapshotResult, 1)
	snapshotChMu.Lock()
	snapshotCh = ch
	snapshotSent = false
	snapshotChMu.Unlock()
	out := make(chan snapshotResult, 1)
	go func() {
		defer func() { <-snapshotSem }()
		select {
		case r := <-ch:
			out <- r
		case <-time.After(snapshotGiveUp):
			giveUp(ch)
			out <- snapshotResult{err: errors.New("wkwebview: snapshot never completed")}
		}
	}()
	dispatchMain(func() {
		snapshotChMu.Lock()
		if snapshotCh != ch {
			// Given up before this ran: asking WebKit now would only produce a
			// completion nobody waits for.
			snapshotChMu.Unlock()
			return
		}
		if !v.open() {
			// Nothing was asked of WebKit, so no completion is owed.
			snapshotCh = nil
			snapshotChMu.Unlock()
			ch <- snapshotResult{err: errors.New("wkwebview: the window is closed")}
			return
		}
		snapshotSent = true
		snapshotChMu.Unlock()
		v.wk.Send(sel("takeSnapshotWithConfiguration:completionHandler:"), objc.ID(0), objc.ID(block))
	})
	select {
	case r := <-out:
		return r.png, r.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (v *view) open() bool { return v.wk != 0 && !v.gone.Load() }
