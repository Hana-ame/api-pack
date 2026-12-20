package common

import (
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/netip"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	myfetch "github.com/Hana-ame/api-pack/pkg/fetch/v2"
	tools "github.com/Hana-ame/api-pack/pkg/utils"
)

const (
	// DefaultRotationThreshold 单个槽位的轮换阈值
	DefaultRotationThreshold = 1000
	// DefaultCleanupDelay 删除旧 IP 的延迟时间
	DefaultCleanupDelay = 90 * time.Second * 20
	// DefaultPoolSize 默认并发 IP 数量
	DefaultPoolSize = 8
	// warmupCooldownSec 同一槽位按需 ping 预热的最小间隔（秒），防止并发失败时 fork 风暴
	warmupCooldownSec = 5
)

// 所有槽位共享 TLS ClientSessionCache，重连时走 TLS Session Resumption 省去完整握手 CPU
var sharedTLSClientSessionCache = tls.NewLRUClientSessionCache(128)

// RotatorOptions 控制 exhentai 与 exhentai/stream 之间的行为差异
type RotatorOptions struct {
	PoolSize        int
	BackupIP        string
	WarmupOnPrepare bool // 添加新 IP 后是否 ping 网关预热邻居表
	WarmupOnRetry   bool // 请求失败时是否 ping 网关后同步重试一次
}

type slotClient struct {
	*myfetch.Client
	*netip.Addr
}

type targetDialer struct {
	address string
	*net.Dialer
}

func (d targetDialer) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	return d.Dialer.DialContext(ctx, network, d.address)
}

// clientSlot 代表连接池中的一个“槽位”，负责管理单个 IP 的生命周期
type clientSlot struct {
	id              int
	ipManager       *myfetch.Manager
	targetIP        string
	warmupOnPrepare bool
	warmupOnRetry   bool

	currentClientHolder atomic.Value
	usageCounter        int64
	lastWarmupUnix      int64

	rotationMu sync.Mutex
	nextClient *slotClient
}

func newClientSlot(id int, manager *myfetch.Manager, targetIP string, warmupOnPrepare, warmupOnRetry bool) (*clientSlot, error) {
	slot := &clientSlot{
		id:              id,
		ipManager:       manager,
		targetIP:        targetIP,
		warmupOnPrepare: warmupOnPrepare,
		warmupOnRetry:   warmupOnRetry,
	}

	current, err := slot.prepareNewClient()
	if err != nil {
		return nil, err
	}
	slot.currentClientHolder.Store(current)

	next, err := slot.prepareNewClient()
	if err != nil {
		_ = slot.ipManager.DelAddr(*(current.Addr))
		return nil, err
	}
	slot.nextClient = next

	return slot, nil
}

func newUpstreamTransport(dialCtx func(ctx context.Context, network, addr string) (net.Conn, error)) *http.Transport {
	return &http.Transport{
		DialContext: dialCtx,
		// 显式开启 HTTP/2：自定义 TLSClientConfig 时 Go 默认会退化为 HTTP/1.1
		ForceAttemptHTTP2: true,
		TLSClientConfig: &tls.Config{
			ServerName:         TargetHost,
			ClientSessionCache: sharedTLSClientSessionCache,
		},
		MaxIdleConns:        100,
		MaxIdleConnsPerHost: 100,
		MaxConnsPerHost:     200,
		IdleConnTimeout:     90 * time.Second,
		TLSHandshakeTimeout: 10 * time.Second,
		// 调大读写缓冲（默认 4KB），减少 HTML 与图片流场景下的系统调用次数
		ReadBufferSize:  32 * 1024,
		WriteBufferSize: 32 * 1024,
	}
}

func (s *clientSlot) prepareNewClient() (*slotClient, error) {
	ip, err := s.ipManager.GenerateIP()
	if err != nil {
		return nil, fmt.Errorf("slot %d generate ip failed: %w", s.id, err)
	}

	if err := s.ipManager.AddAddr(ip); err != nil {
		return nil, fmt.Errorf("slot %d add addr failed: %w", s.id, err)
	}

	if s.warmupOnPrepare {
		if err := s.ipManager.WarmupRetry(ip, 2); err != nil {
			log.Printf("[Slot %d] warmup %s failed (will retry on demand): %v", s.id, ip, err)
		}
	}

	dial := (targetDialer{
		address: s.targetIP,
		Dialer: &net.Dialer{
			LocalAddr: &net.TCPAddr{IP: ip.AsSlice()},
			Timeout:   15 * time.Second,
			KeepAlive: 30 * time.Second,
		},
	}).DialContext

	c := &slotClient{
		Addr: &ip,
		Client: &myfetch.Client{
			Client: &http.Client{
				Timeout:   30 * time.Second,
				Transport: newUpstreamTransport(dial),
				CheckRedirect: func(req *http.Request, via []*http.Request) error {
					return http.ErrUseLastResponse
				},
			},
		},
	}
	return c, nil
}

func (s *clientSlot) getCurrentClient() *slotClient {
	return s.currentClientHolder.Load().(*slotClient)
}

func (s *clientSlot) tryThrottledWarmup(addr netip.Addr) {
	now := time.Now().Unix()
	last := atomic.LoadInt64(&s.lastWarmupUnix)
	if now-last < warmupCooldownSec {
		return
	}
	if !atomic.CompareAndSwapInt64(&s.lastWarmupUnix, last, now) {
		return
	}
	if warmErr := s.ipManager.Warmup(addr); warmErr != nil {
		log.Printf("[Slot %d] warmup %s before retry failed: %v", s.id, addr, warmErr)
	}
}

func (s *clientSlot) execute(method, url string, header http.Header, body io.Reader) (*http.Response, error) {
	current := s.getCurrentClient()
	count := atomic.AddInt64(&s.usageCounter, 1)

	if count >= DefaultRotationThreshold {
		if s.rotationMu.TryLock() {
			s.performRotation(current)
			current = s.getCurrentClient()
		}
	}

	resp, err := current.Fetch(method, url, header, body)
	if err != nil {
		if s.warmupOnRetry && (body == nil || body == http.NoBody) {
			s.tryThrottledWarmup(*current.Addr)
			resp, err = current.Fetch(method, url, header, body)
		}
		if err != nil {
			atomic.AddInt64(&s.usageCounter, 10)
			return resp, err
		}
	}

	resp.Header.Add("X-SERVED-BY", current.Addr.String())
	return resp, err
}

func (s *clientSlot) performRotation(oldClient *slotClient) {
	if s.nextClient == nil {
		s.rotationMu.Unlock()
		atomic.AddInt64(&s.usageCounter, -100)
		return
	}

	next := s.nextClient
	s.currentClientHolder.Store(next)
	s.nextClient = nil
	atomic.StoreInt64(&s.usageCounter, 0)
	s.rotationMu.Unlock()

	log.Printf("[Slot %d] Rotated: %s -> %s", s.id, oldClient.Addr, next.Addr)
	go s.backgroundPrepare(oldClient)
}

func (s *clientSlot) backgroundPrepare(oldClient *slotClient) {
	newNext, err := s.prepareNewClient()
	if err != nil {
		log.Printf("[Slot %d] ERROR preparing next: %v", s.id, err)
	} else {
		s.rotationMu.Lock()
		s.nextClient = newNext
		s.rotationMu.Unlock()
		log.Printf("[Slot %d] Backup ready: %s", s.id, newNext.Addr)
	}

	time.Sleep(DefaultCleanupDelay)
	oldClient.Client.CloseIdleConnections()
	if err := s.ipManager.DelAddr(*(oldClient.Addr)); err != nil {
		log.Printf("[Slot %d] cleanup error: %v", s.id, err)
	}
}

// IPRotator 管理多 IPv6 槽位轮询与回退客户端，供 exhentai 与 exhentai/stream 共用
type IPRotator struct {
	slots        []*clientSlot
	rrCounter    uint64
	backupClient *myfetch.Client
	maxRetry     int
}

func NewIPRotator(manager *myfetch.Manager, opts RotatorOptions) (*IPRotator, error) {
	poolSize := opts.PoolSize
	if poolSize <= 0 {
		poolSize = DefaultPoolSize
	}

	targetIP := tools.Or(os.Getenv("EX_TARGET_IP"), "exhentai.org:443")

	rotator := &IPRotator{
		slots:    make([]*clientSlot, poolSize),
		maxRetry: tools.Atoi(os.Getenv("EX_MAX_RETRY"), 0),
	}

	log.Printf("Initializing IPRotator with pool size: %d...", poolSize)

	var wg sync.WaitGroup
	var initErr error
	var errMu sync.Mutex

	for i := 0; i < poolSize; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			slot, err := newClientSlot(idx, manager, targetIP, opts.WarmupOnPrepare, opts.WarmupOnRetry)
			if err != nil {
				errMu.Lock()
				initErr = err
				errMu.Unlock()
				return
			}
			rotator.slots[idx] = slot
		}(i)
	}
	wg.Wait()

	if initErr != nil {
		return nil, fmt.Errorf("failed to init slots: %w", initErr)
	}

	if opts.BackupIP != "" {
		if addr, err := netip.ParseAddr(opts.BackupIP); err == nil {
			dial := (&net.Dialer{
				LocalAddr: &net.TCPAddr{IP: addr.AsSlice()},
				Timeout:   5 * time.Second,
				KeepAlive: 30 * time.Second,
			}).DialContext

			rotator.backupClient = &myfetch.Client{
				Client: &http.Client{
					Timeout:   30 * time.Second,
					Transport: newUpstreamTransport(dial),
					CheckRedirect: func(req *http.Request, via []*http.Request) error {
						return http.ErrUseLastResponse
					},
				},
			}
			log.Println("IPRotator backup IP ready", rotator.backupClient, addr, opts.BackupIP)
		}
	}

	log.Println("IPRotator initialized successfully.")
	return rotator, nil
}

func (r *IPRotator) Fetch(method, url string, header http.Header, body io.Reader) (*http.Response, error) {
	reqNum := atomic.AddUint64(&r.rrCounter, 1)
	slotIdx := reqNum % uint64(len(r.slots))
	return r.slots[slotIdx].execute(method, url, header, body)
}

func (r *IPRotator) FetchWithRetry(method, url string, header http.Header, body io.Reader) (*http.Response, error) {
	resp, err := r.Fetch(method, url, header, body)
	if err == nil {
		resp.Header.Add("X-Retry-Count", "0")
		return resp, err
	}

	for cnt := 0; cnt < r.maxRetry; cnt++ {
		resp, err = r.Fetch(method, url, header, body)
		if err == nil {
			resp.Header.Add("X-Retry-Count", strconv.Itoa(cnt))
			return resp, err
		}
	}

	if err != nil && r.backupClient != nil {
		resp, err = r.backupClient.Fetch(method, url, header, body)
		if err != nil {
			return resp, err
		}
		resp.Header.Add("X-Retry-Count", "-1")
		return resp, err
	}

	return resp, err
}
