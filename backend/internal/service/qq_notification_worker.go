package service

import (
	"context"
	"log"
	"sync"
	"time"
)

// Wake coalesces local changes; durable polling remains the restart fallback.
func (s *QQNotificationService) Wake() {
	select {
	case s.deliveryWake <- struct{}{}:
	default:
	}
	select {
	case s.reconcileWake <- struct{}{}:
	default:
	}
}

func (s *QQNotificationService) Start(parent context.Context) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cancel != nil {
		return
	}
	ctx, cancel := context.WithCancel(parent)
	s.cancel, s.done = cancel, make(chan struct{})
	done := s.done
	go func() {
		defer close(done)
		var workers sync.WaitGroup
		workers.Add(2)
		go func() { defer workers.Done(); s.reconcileLoop(ctx) }()
		go func() { defer workers.Done(); s.deliveryLoop(ctx) }()
		workers.Wait()
	}()
}

func (s *QQNotificationService) Stop(ctx context.Context) error {
	s.mu.Lock()
	cancel, done := s.cancel, s.done
	s.mu.Unlock()
	if cancel == nil {
		return nil
	}
	cancel()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-done:
		s.mu.Lock()
		if s.done == done {
			s.cancel = nil
			s.done = nil
		}
		s.mu.Unlock()
		return nil
	}
}

func (s *QQNotificationService) reconcileLoop(ctx context.Context) {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for ctx.Err() == nil {
		s.reconcileOnce(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-s.reconcileWake:
		}
	}
}

func (s *QQNotificationService) reconcileOnce(parent context.Context) {
	ctx, cancel := context.WithTimeout(parent, 25*time.Second)
	defer cancel()
	deleted, err := s.repo.Reconcile(ctx, time.Now().UTC(), 200)
	if err != nil && parent.Err() == nil {
		log.Printf("[QQNotification] reconcile_failed")
	}
	if len(deleted) == 0 {
		return
	}
	s.mu.Lock()
	hook := s.onAccountsDeleted
	s.mu.Unlock()
	if hook != nil {
		cleanup, cleanupCancel := context.WithTimeout(context.WithoutCancel(parent), 5*time.Second)
		defer cleanupCancel()
		hook(cleanup, deleted)
	}
}

func (s *QQNotificationService) deliveryLoop(ctx context.Context) {
	timer := time.NewTimer(time.Hour)
	defer timer.Stop()
	for ctx.Err() == nil {
		check, cancel := context.WithTimeout(ctx, 5*time.Second)
		config, err := s.repo.GetConfig(check)
		cancel()
		delay := 30 * time.Second
		if err == nil && config.Enabled {
			delay = time.Second
			for i := 0; i < 5 && ctx.Err() == nil; i++ {
				if !s.deliverOne(ctx) {
					break
				}
			}
		}
		timer.Reset(delay)
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		case <-s.deliveryWake:
		}
	}
}

func (s *QQNotificationService) deliverOne(parent context.Context) bool {
	ctx, cancel := context.WithTimeout(parent, 20*time.Second)
	defer cancel()
	delivery, err := s.repo.Claim(ctx, time.Now().UTC(), 2*time.Minute)
	if err != nil {
		if parent.Err() == nil {
			log.Printf("[QQNotification] claim_failed")
		}
		return false
	}
	if delivery == nil {
		return false
	}
	config, err := s.repo.IsCurrent(ctx, delivery, time.Now().UTC())
	if err != nil {
		return false
	}
	if config == nil {
		return true
	}
	if !config.Enabled || config.AccessToken == "" {
		return false
	}
	messageID, err := s.bot.send(ctx, config.Endpoint, config.AccessToken, delivery.QQGroupID, formatQQNotification(delivery.Event))
	if err != nil {
		if parent.Err() != nil {
			return false
		}
		ack, ackCancel := context.WithTimeout(context.WithoutCancel(parent), 5*time.Second)
		defer ackCancel()
		if retryErr := s.repo.Fail(ack, delivery.ID, delivery.ClaimVersion, "qq_send_failed", time.Now().UTC()); retryErr != nil {
			log.Printf("[QQNotification] retry_record_failed id=%d", delivery.ID)
		}
		return true
	}
	ack, ackCancel := context.WithTimeout(context.WithoutCancel(parent), 5*time.Second)
	defer ackCancel()
	if err := s.repo.Complete(ack, delivery.ID, delivery.ClaimVersion, messageID, time.Now().UTC()); err != nil {
		log.Printf("[QQNotification] acknowledgement_failed id=%d", delivery.ID)
	}
	return true
}
