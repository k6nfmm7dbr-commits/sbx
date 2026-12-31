package api

import (
	"container/list"
	"net/http"
	"sync"
	"time"
)

// 面板每个标签页默认每秒产生约 0.625 次轮询（live 0.5/s + summary 0.125/s），
// 50 req/s、100 burst 给多标签页与人工操作留出很大余量，同时能限制异常请求洪泛。
const (
	apiRatePerSecond = 50.0
	apiRateBurst     = 100.0
	apiRateMaxIPs    = 8192
	apiRateGCPeriod  = 30 * time.Second
	apiRateIdleTTL   = 2 * time.Minute
)

type apiRateBucket struct {
	elem   *list.Element
	tokens float64
	last   time.Time
}

// apiRateLimiter 是按 RemoteAddr IP 限制的有界令牌桶。状态容量固定，过期项按周期回收；
// 表满时优先淘汰单次访问，避免挤掉仍在限流的桶。绝不读取 X-Forwarded-For，因为它可由
// 任意客户端伪造，采信会让攻击者绕过限速并用虚构地址撑爆状态表。
type apiRateLimiter struct {
	mu      sync.Mutex
	clients map[string]apiRateBucket
	lastGC  time.Time
	order   sourceOrder
}

// 分级 LRU：单次、重复和已封禁来源分别排序，避免满表后每次插入都扫描全表。
// 移动/删除时 list.Remove 对非本队列的元素不做操作。
type sourceOrder struct{ single, protected, banned list.List }

func (o *sourceOrder) remove(e *list.Element) {
	if e != nil {
		o.single.Remove(e)
		o.protected.Remove(e)
		o.banned.Remove(e)
	}
}

func (o *sourceOrder) touch(key string, e *list.Element, q *list.List) *list.Element {

	if e != nil {
		q.MoveToFront(e)
		if q.Front() == e {
			return e
		}
		o.remove(e)
	}
	return q.PushFront(key)
}

// 满表时即使周期 GC 尚未到期也先回收各队尾的过期项。
func (o *sourceOrder) expire(expired func(string) bool, drop func(string)) {
	for _, q := range []*list.List{&o.single, &o.protected, &o.banned} {
		for q.Len() > 0 {
			e := q.Back()
			key := e.Value.(string)
			if !expired(key) {
				break
			}
			q.Remove(e)
			drop(key)
		}
	}
}

func (l *apiRateLimiter) allowIP(ip string, now time.Time) bool {
	if ip == "" {
		ip = "<unknown>"
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.clients == nil {
		l.clients = make(map[string]apiRateBucket)
	}
	if l.lastGC.IsZero() || now.Sub(l.lastGC) >= apiRateGCPeriod {
		for key, bucket := range l.clients {
			if now.Sub(bucket.last) > apiRateIdleTTL {
				l.order.remove(bucket.elem)
				delete(l.clients, key)
			}
		}
		l.lastGC = now
	}

	bucket, exists := l.clients[ip]
	if !exists {
		if len(l.clients) >= apiRateMaxIPs {
			l.order.expire(func(k string) bool { return now.Sub(l.clients[k].last) > apiRateIdleTTL }, func(k string) { delete(l.clients, k) })
		}
		if len(l.clients) >= apiRateMaxIPs {
			e := l.order.single.Back()
			if e == nil {
				// 全部来源都近期连续访问过时，只有自然补满的桶可以安全重置。
				e = l.order.protected.Back()
				if e == nil {
					return false
				}
				old := l.clients[e.Value.(string)]
				if old.tokens+now.Sub(old.last).Seconds()*apiRatePerSecond < apiRateBurst {
					return false
				}
			}
			l.order.remove(e)
			delete(l.clients, e.Value.(string))
		}
		l.clients[ip] = apiRateBucket{tokens: apiRateBurst - 1, last: now, elem: l.order.touch(ip, nil, &l.order.single)}
		return true
	}
	elapsed := now.Sub(bucket.last).Seconds()
	if elapsed < 0 { // 时钟回拨不应凭空补 token。
		elapsed = 0
		now = bucket.last
	}
	bucket.tokens += elapsed * apiRatePerSecond
	if bucket.tokens > apiRateBurst {
		bucket.tokens = apiRateBurst
	}
	bucket.last = now
	q := &l.order.single
	if bucket.tokens < apiRateBurst {
		q = &l.order.protected
	}
	bucket.elem = l.order.touch(ip, bucket.elem, q)
	if bucket.tokens < 1 {
		l.clients[ip] = bucket
		return false
	}
	bucket.tokens--
	l.clients[ip] = bucket
	return true
}

func (l *apiRateLimiter) allowRequest(r *http.Request, now time.Time) bool {
	return l.allowIP(loginClientKey(r), now)
}

func (l *apiRateLimiter) size() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.clients)
}
