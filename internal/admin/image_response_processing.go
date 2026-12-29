package admin

import (
	"context"
	"sync"
)

type imageResponseProcessingWaiter struct {
	queued bool
}

// AcquireImageResponseProcessingSlot 以 FIFO 顺序限制图片响应解析和落盘并发。
// 超出配置队列容量的请求按 FIFO 等待进入有界队列，等待期间可取消。
func (s *Store) AcquireImageResponseProcessingSlot(ctx context.Context) (func(), error) {
	if s == nil {
		return func() {}, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	s.imageResponseProcessingMu.Lock()
	if s.imageResponseProcessingChanged == nil {
		s.imageResponseProcessingChanged = make(chan struct{})
	}
	settings := s.PublicSettings()
	workers := boundedImageResponseSetting(settings["image_response_processing_concurrency"], 16, 1, 256)
	queueSize := boundedImageResponseSetting(settings["image_response_processing_queue_size"], 256, 1, 4096)
	if s.imageResponseProcessingActive < workers && len(s.imageResponseProcessingWaiters) == 0 && len(s.imageResponseProcessingAdmissionWaiters) == 0 {
		s.imageResponseProcessingActive++
		s.imageResponseProcessingMu.Unlock()
		return s.imageResponseProcessingRelease(), nil
	}
	waiter := &imageResponseProcessingWaiter{}
	if len(s.imageResponseProcessingWaiters) < queueSize && len(s.imageResponseProcessingAdmissionWaiters) == 0 {
		waiter.queued = true
		s.imageResponseProcessingWaiters = append(s.imageResponseProcessingWaiters, waiter)
	} else {
		s.imageResponseProcessingAdmissionWaiters = append(s.imageResponseProcessingAdmissionWaiters, waiter)
	}
	s.signalImageResponseProcessingChangedLocked()
	for {
		if err := ctx.Err(); err != nil {
			s.removeImageResponseProcessingWaiterLocked(waiter)
			s.promoteImageResponseProcessingWaitersLocked(queueSize)
			s.signalImageResponseProcessingChangedLocked()
			s.imageResponseProcessingMu.Unlock()
			return nil, err
		}
		settings = s.PublicSettings()
		workers = boundedImageResponseSetting(settings["image_response_processing_concurrency"], 16, 1, 256)
		queueSize = boundedImageResponseSetting(settings["image_response_processing_queue_size"], 256, 1, 4096)
		if waiter.queued && len(s.imageResponseProcessingWaiters) > 0 && s.imageResponseProcessingWaiters[0] == waiter && s.imageResponseProcessingActive < workers {
			s.imageResponseProcessingWaiters[0] = nil
			s.imageResponseProcessingWaiters = s.imageResponseProcessingWaiters[1:]
			s.imageResponseProcessingActive++
			s.promoteImageResponseProcessingWaitersLocked(queueSize)
			s.signalImageResponseProcessingChangedLocked()
			s.imageResponseProcessingMu.Unlock()
			return s.imageResponseProcessingRelease(), nil
		}
		changed := s.imageResponseProcessingChanged
		s.imageResponseProcessingMu.Unlock()
		select {
		case <-ctx.Done():
			s.imageResponseProcessingMu.Lock()
			s.removeImageResponseProcessingWaiterLocked(waiter)
			settings = s.PublicSettings()
			queueSize = boundedImageResponseSetting(settings["image_response_processing_queue_size"], 256, 1, 4096)
			s.promoteImageResponseProcessingWaitersLocked(queueSize)
			s.signalImageResponseProcessingChangedLocked()
			s.imageResponseProcessingMu.Unlock()
			return nil, ctx.Err()
		case <-changed:
		}
		s.imageResponseProcessingMu.Lock()
	}
}

func (s *Store) imageResponseProcessingRelease() func() {
	var once sync.Once
	return func() {
		once.Do(func() {
			s.imageResponseProcessingMu.Lock()
			s.imageResponseProcessingActive--
			settings := s.PublicSettings()
			queueSize := boundedImageResponseSetting(settings["image_response_processing_queue_size"], 256, 1, 4096)
			s.promoteImageResponseProcessingWaitersLocked(queueSize)
			s.signalImageResponseProcessingChangedLocked()
			s.imageResponseProcessingMu.Unlock()
		})
	}
}

func (s *Store) removeImageResponseProcessingWaiterLocked(waiter *imageResponseProcessingWaiter) {
	for index, current := range s.imageResponseProcessingWaiters {
		if current == waiter {
			copy(s.imageResponseProcessingWaiters[index:], s.imageResponseProcessingWaiters[index+1:])
			s.imageResponseProcessingWaiters[len(s.imageResponseProcessingWaiters)-1] = nil
			s.imageResponseProcessingWaiters = s.imageResponseProcessingWaiters[:len(s.imageResponseProcessingWaiters)-1]
			return
		}
	}
	for index, current := range s.imageResponseProcessingAdmissionWaiters {
		if current == waiter {
			copy(s.imageResponseProcessingAdmissionWaiters[index:], s.imageResponseProcessingAdmissionWaiters[index+1:])
			s.imageResponseProcessingAdmissionWaiters[len(s.imageResponseProcessingAdmissionWaiters)-1] = nil
			s.imageResponseProcessingAdmissionWaiters = s.imageResponseProcessingAdmissionWaiters[:len(s.imageResponseProcessingAdmissionWaiters)-1]
			return
		}
	}
}

func (s *Store) promoteImageResponseProcessingWaitersLocked(queueSize int) {
	for len(s.imageResponseProcessingWaiters) < queueSize && len(s.imageResponseProcessingAdmissionWaiters) > 0 {
		waiter := s.imageResponseProcessingAdmissionWaiters[0]
		s.imageResponseProcessingAdmissionWaiters[0] = nil
		s.imageResponseProcessingAdmissionWaiters = s.imageResponseProcessingAdmissionWaiters[1:]
		waiter.queued = true
		s.imageResponseProcessingWaiters = append(s.imageResponseProcessingWaiters, waiter)
	}
}

func boundedImageResponseSetting(value any, fallback, minimum, maximum int) int {
	parsed := toInt(value, fallback)
	if parsed < minimum {
		return minimum
	}
	if parsed > maximum {
		return maximum
	}
	return parsed
}

func (s *Store) signalImageResponseProcessingChangedLocked() {
	close(s.imageResponseProcessingChanged)
	s.imageResponseProcessingChanged = make(chan struct{})
}

func (s *Store) notifyImageResponseProcessingSettingsChanged() {
	s.imageResponseProcessingMu.Lock()
	if s.imageResponseProcessingChanged == nil {
		s.imageResponseProcessingChanged = make(chan struct{})
	}
	s.signalImageResponseProcessingChangedLocked()
	s.imageResponseProcessingMu.Unlock()
}

func (s *Store) ImageResponseProcessingSnapshot() (active, queued int) {
	if s == nil {
		return 0, 0
	}
	s.imageResponseProcessingMu.Lock()
	defer s.imageResponseProcessingMu.Unlock()
	return s.imageResponseProcessingActive, len(s.imageResponseProcessingWaiters) + len(s.imageResponseProcessingAdmissionWaiters)
}
