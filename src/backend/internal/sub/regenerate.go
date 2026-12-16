package sub

import (
	"context"
	"errors"
	"log"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"lattix/backend/internal/store"
)

const (
	regenerationDebounce = 150 * time.Millisecond
	// regeneratorWorkers 是有界并发发布 worker 数：不同用户并行发布（复用 64 桶
	// 用户发布锁保证同一用户互斥），把全员重发布的墙钟时间降到约 1/4。
	regeneratorWorkers = 4
)

type pendingPublication struct {
	version uint64
	epoch   uint64 // 入队时的 catalogEpoch：共享 catalog 落后于该代数时禁止复用
	baseURL string
	force   bool // 显式手动刷新：即使 sourceSHA 未变也强制生成新修订，禁止后台跳过
}

func (s *Server) StartRegenerator(ctx context.Context) {
	s.startOnce.Do(func() {
		if err := s.st.RecoverSubscriptionPublicationJobs(ctx); err != nil {
			log.Printf("subscription: recover publication jobs: %v", err)
		}
		s.wakeRegenerator()
		s.queueWG.Add(1)
		go func() {
			defer s.queueWG.Done()
			s.runRegenerator(ctx)
		}()
	})
}

func (s *Server) WaitRegenerator(ctx context.Context) error {
	done := make(chan struct{})
	go func() {
		s.queueWG.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *Server) EnqueueUsers(userIDs []int64, baseURL string) {
	s.enqueueUsers(userIDs, baseURL, false)
}

// EnqueueUsersForce 入队手动/强制重发布：pending 记录显式 force 标记，后台
// worker 即使 allowSkip=true 也不得按 sourceSHA 未变吞掉强制刷新请求。
func (s *Server) EnqueueUsersForce(userIDs []int64, baseURL string) {
	s.enqueueUsers(userIDs, baseURL, true)
}

func (s *Server) enqueueUsers(userIDs []int64, baseURL string, force bool) {
	if len(userIDs) == 0 {
		return
	}
	s.rememberBaseURL(baseURL)
	baseURL = strings.TrimRight(baseURL, "/")
	// 必须在写入 pending 之前推进 catalogEpoch：确保 worker 读到新 pending 版本时
	// 一定能看到 epoch 已变化，从而丢弃过期的批次共享 catalog。
	epoch := s.catalogEpoch.Add(1)
	s.queueMu.Lock()
	for _, userID := range userIDs {
		if userID <= 0 {
			continue
		}
		s.queueSeq++
		pendingForce := force
		if existing := s.pending[userID]; existing.version != 0 && existing.force {
			pendingForce = true
		}
		s.pending[userID] = pendingPublication{version: s.queueSeq, epoch: epoch, baseURL: baseURL, force: pendingForce}
		s.queued[userID] = baseURL
	}
	s.queueMu.Unlock()
	s.wakeRegenerator()
}

func (s *Server) wakeRegenerator() {
	select {
	case s.queueWake <- struct{}{}:
	default:
	}
}

// RegenerateUser 用于管理员显式刷新：返回时全部格式已经原子发布，失败直接返回。
// 显式刷新总是强制重生成（即使 source_sha256 未变），确保升级自愈等场景落新修订。
func (s *Server) RegenerateUser(ctx context.Context, userID int64, baseURL string) error {
	s.EnqueueUsersForce([]int64{userID}, baseURL)
	return s.publishPendingUserMode(ctx, userID, false)
}

func (s *Server) EnqueueUsersForNode(ctx context.Context, nodeID int64) error {
	chain, err := s.st.ChainByServiceNode(ctx, nodeID)
	if err != nil {
		return err
	}
	if chain != nil {
		return s.EnqueueCatalogUsers(ctx, "")
	}
	ids, err := s.st.SubscriptionUserIDsForNode(ctx, nodeID)
	if err != nil {
		return err
	}
	s.EnqueueUsers(ids, "")
	return nil
}

func (s *Server) EnqueueUsersForChain(ctx context.Context, _ int64) error {
	return s.EnqueueCatalogUsers(ctx, "")
}

func (s *Server) EnqueueUsersForEndpoint(ctx context.Context, _ int64) error {
	return s.EnqueueCatalogUsers(ctx, "")
}

func (s *Server) EnqueueUsersForServer(ctx context.Context, _ int64, baseURL string) error {
	return s.EnqueueCatalogUsers(ctx, baseURL)
}

func (s *Server) EnqueueCatalogUsers(ctx context.Context, baseURL string) error {
	ids, err := s.st.CatalogUserIDs(ctx)
	if err != nil {
		return err
	}
	s.EnqueueUsers(ids, baseURL)
	return nil
}

func (s *Server) runRegenerator(ctx context.Context) {
	retry := time.NewTicker(15 * time.Second)
	defer retry.Stop()
	// 周期性兜底回收孤儿内容 blob（如删除用户/替换模板后遗留内容）；发布批次结束时
	// 另有轻量候选回收。
	blobGC := time.NewTicker(10 * time.Minute)
	defer blobGC.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-blobGC.C:
			s.pruneOrphanSubscriptionBlobs(ctx)
			continue
		case <-s.queueWake:
		case <-retry.C:
		}
		timer := time.NewTimer(regenerationDebounce)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		for ctx.Err() == nil {
			processed := s.processQueuedSubscriptionJobs(ctx)
			queued := s.takeQueued()
			s.publishPendingUsersPool(ctx, queued)
			if !processed && len(queued) == 0 {
				break
			}
		}
	}
}

func (s *Server) processQueuedSubscriptionJobs(ctx context.Context) bool {
	users, err := s.st.QueuedSubscriptionPublicationUserIDs(ctx)
	if err != nil {
		log.Printf("subscription: list queued publication users: %v", err)
		return false
	}
	if len(users) == 0 {
		return false
	}
	catalog, err := s.loadSubscriptionCatalog(ctx)
	if err != nil {
		log.Printf("subscription: load catalog for queued publications: %v", err)
		catalog = nil
	}
	workerCount := regeneratorWorkers
	if len(users) < workerCount {
		workerCount = len(users)
	}
	jobs := make(chan int64)
	var wg sync.WaitGroup
	var processed atomic.Bool
	for i := 0; i < workerCount; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for userID := range jobs {
				if ctx.Err() != nil {
					continue
				}
				lock := s.publishLock(userID)
				lock.Lock()
				err := s.processNextSubscriptionJobLockedWithCatalog(ctx, userID, catalog)
				lock.Unlock()
				switch {
				case err == nil:
					processed.Store(true)
				case !errors.Is(err, store.ErrNotFound):
					log.Printf("subscription: process queued publication for user %d: %v", userID, err)
				}
			}
		}()
	}
	for _, userID := range users {
		if ctx.Err() != nil {
			break
		}
		select {
		case jobs <- userID:
		case <-ctx.Done():
		}
		if ctx.Err() != nil {
			break
		}
	}
	close(jobs)
	wg.Wait()
	if processed.Load() && ctx.Err() == nil {
		s.pruneOrphanSubscriptionBlobs(ctx)
	}
	return processed.Load()
}

// publishPendingUsersPool 用有界 worker 池并行发布在内存队列中的用户（每个 worker
// 复用发布锁保证同用户互斥；背景重发布允许按 source_sha256 跳过无变化用户）。
func (s *Server) publishPendingUsersPool(ctx context.Context, queued map[int64]string) {
	if len(queued) == 0 {
		return
	}
	ids := make([]int64, 0, len(queued))
	for userID := range queued {
		ids = append(ids, userID)
	}
	// 整批发布只加载一次目录快照，所有并发 worker 共享只读视图（零重复目录 SQL）。
	catalog, err := s.loadSubscriptionCatalog(ctx)
	if err != nil {
		log.Printf("subscription: load catalog for regeneration batch: %v", err)
		catalog = nil
	}
	workerCount := regeneratorWorkers
	if len(ids) < workerCount {
		workerCount = len(ids)
	}
	jobs := make(chan int64)
	var wg sync.WaitGroup
	for i := 0; i < workerCount; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for userID := range jobs {
				if ctx.Err() != nil {
					continue
				}
				publishCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
				err := s.publishPendingUserModeWithCatalog(publishCtx, userID, true, catalog)
				cancel()
				if err != nil {
					log.Printf("subscription: regenerate user %d: %v", userID, err)
				}
			}
		}()
	}
	for _, userID := range ids {
		if ctx.Err() != nil {
			break
		}
		select {
		case jobs <- userID:
		case <-ctx.Done():
		}
		if ctx.Err() != nil {
			break
		}
	}
	close(jobs)
	wg.Wait()
	if ctx.Err() == nil {
		s.pruneOrphanSubscriptionBlobs(ctx)
	}
}

func (s *Server) processNextSubscriptionJobLocked(ctx context.Context, userID int64) error {
	return s.processNextSubscriptionJobLockedWithCatalog(ctx, userID, nil)
}

func (s *Server) processNextSubscriptionJobLockedWithCatalog(ctx context.Context, userID int64, catalog *catalogSnapshot) error {
	job, err := s.st.ClaimSubscriptionPublicationJob(ctx, userID)
	if err != nil {
		return err
	}
	pending := s.pendingPublication(userID)
	baseURL := job.BaseURL
	if baseURL == "" {
		baseURL = s.currentBaseURL()
	}
	pendingBaseURL := pending.baseURL
	if pendingBaseURL == "" {
		pendingBaseURL = s.currentBaseURL()
	}
	publishCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	publishCtx, err = store.WithSubscriptionPublicationJob(publishCtx, job)
	if err == nil {
		// 共享目录快照若落后于入队后的最新代数，先重新加载最新目录再发布；加载失败
		// 时传 nil 交由 publishUserLockedWithCatalog 走单用户加载并记录 generation error。
		if fresh, refreshErr := s.freshCatalog(publishCtx, catalog, pending.epoch); refreshErr != nil {
			catalog = nil
		} else {
			catalog = fresh
		}
		_, err = s.publishUserLockedWithCatalog(publishCtx, userID, baseURL, catalog)
	}
	if err == nil {
		if pending.version != 0 && strings.TrimRight(baseURL, "/") == pendingBaseURL &&
			!s.clearPendingPublication(userID, pending.version) && s.observer != nil {
			s.observer.NotifyUserPublished(userID, nil)
		}
		return nil
	}
	if ctx.Err() != nil {
		finishCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if err := s.st.RequeueSubscriptionPublicationJob(finishCtx, job); err != nil {
			log.Printf("subscription: requeue interrupted publication %s: %v", job.ID, err)
		}
		s.wakeRegenerator()
		return ctx.Err()
	}
	log.Printf("subscription: publish %s job %s for user %d: %v", job.Kind, job.ID, userID, err)
	return s.st.FailSubscriptionPublicationJob(ctx, job, "订阅生成失败，请重试")
}

func (s *Server) pendingPublication(userID int64) pendingPublication {
	s.queueMu.Lock()
	defer s.queueMu.Unlock()
	return s.pending[userID]
}

// clearPendingPublication reports whether a newer background request remains.
func (s *Server) clearPendingPublication(userID int64, version uint64) bool {
	s.queueMu.Lock()
	defer s.queueMu.Unlock()
	if s.pending[userID].version == version {
		delete(s.pending, userID)
		delete(s.queued, userID)
	}
	return s.pending[userID].version != 0
}

// publishPendingUser 使后台任务与订阅请求共用同一用户发布锁；读取待更新版本必须
// 在锁内完成，防止后台已经发布后请求重复编译。发布中再次入队则继续生成新版本。
func (s *Server) publishPendingUser(ctx context.Context, userID int64) error {
	return s.publishPendingUserMode(ctx, userID, true)
}

// publishPendingUserMode 是 publishPendingUser 的实现；需要更新待发布版本时，
// 允许按 source_sha256 跳过无变化用户（显式手动刷新与发布任务始终强制）。
func (s *Server) publishPendingUserMode(ctx context.Context, userID int64, allowSkip bool) error {
	if s.pendingPublication(userID).version == 0 {
		return nil
	}
	catalog, err := s.loadSubscriptionCatalog(ctx)
	if err != nil {
		log.Printf("subscription: load catalog for pending user %d: %v", userID, err)
		catalog = nil
	}
	return s.publishPendingUserModeWithCatalog(ctx, userID, allowSkip, catalog)
}

// publishPendingUserModeWithCatalog 复用批次共享目录快照执行单用户待发布任务。
func (s *Server) publishPendingUserModeWithCatalog(ctx context.Context, userID int64, allowSkip bool, catalog *catalogSnapshot) error {
	if s.pendingPublication(userID).version == 0 {
		return nil
	}
	lock := s.publishLock(userID)
	lock.Lock()
	defer lock.Unlock()
	for {
		job := s.pendingPublication(userID)
		if job.version == 0 {
			return nil
		}
		// 拿到用户锁并读取当前 pending job 后校验共享 catalog 代数：落后于入队
		// 代数时必须重新加载最新目录，绝不允许用旧 catalog 走 allowSkip 吞掉新变更。
		fresh, err := s.freshCatalog(ctx, catalog, job.epoch)
		if err != nil {
			if s.observer != nil {
				s.observer.NotifyUserPublished(userID, err)
			}
			return err
		}
		catalog = fresh
		baseURL := job.baseURL
		if baseURL == "" {
			baseURL = s.currentBaseURL()
		}
		skipAllowed := allowSkip && !job.force
		_, err = s.publishUserLockedModeWithCatalog(ctx, userID, baseURL, skipAllowed, catalog)
		if err != nil {
			if s.observer != nil {
				s.observer.NotifyUserPublished(userID, err)
			}
			return err
		}
		if !s.clearPendingPublication(userID, job.version) {
			if s.observer != nil {
				s.observer.NotifyUserPublished(userID, nil)
			}
			return nil
		}
	}
}

// pruneOrphanSubscriptionBlobs 批次发布后清理失去引用的内容寻址 blob（含删除
// 用户/替换模板后的遗留内容）；失败仅记日志，不阻断发布流程。
func (s *Server) pruneOrphanSubscriptionBlobs(ctx context.Context) {
	pruneCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if _, err := s.st.PruneOrphanSubscriptionBlobs(pruneCtx, 0, subscriptionRenderVersion); err != nil {
		log.Printf("subscription: prune orphan content blobs: %v", err)
	}
}

func (s *Server) takeQueued() map[int64]string {
	s.queueMu.Lock()
	defer s.queueMu.Unlock()
	queued := s.queued
	s.queued = make(map[int64]string)
	return queued
}

func (s *Server) rememberBaseURL(baseURL string) {
	baseURL = strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if baseURL == "" {
		return
	}
	s.baseMu.Lock()
	s.lastBase = baseURL
	s.baseMu.Unlock()
}

func (s *Server) currentBaseURL() string {
	s.baseMu.RLock()
	baseURL := s.lastBase
	s.baseMu.RUnlock()
	if baseURL != "" {
		return baseURL
	}
	return strings.TrimRight(s.base(httptest.NewRequest("GET", "http://localhost/", nil)), "/")
}
