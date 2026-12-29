package reorder

import (
	"container/list"
	"slices"
	"time"
)

const (
	KindSearch        = "search"
	KindSearchSticky  = "search_sticky"
	KindSearchRebind  = "search_rebind"
	maxSearchBindings = 4096
)

// searchCache is scoped to one engine and guarded by Engine.mu. Most recent
// first, so expiry and capacity eviction never scan all sessions on a pick.
type searchCache struct {
	byKey map[string]*list.Element
	lru   list.List
}

type searchBinding struct {
	key, authID string
	seen        time.Time
}

func (c *searchCache) remove(el *list.Element) {
	delete(c.byKey, el.Value.(*searchBinding).key)
	c.lru.Remove(el)
}

func (c *searchCache) expire(cutoff time.Time) {
	for el := c.lru.Back(); el != nil && !el.Value.(*searchBinding).seen.After(cutoff); el = c.lru.Back() {
		c.remove(el)
	}
}

func (c *searchCache) bind(key, id string, now time.Time) {
	if c.byKey == nil {
		c.byKey = make(map[string]*list.Element)
	}
	if el := c.byKey[key]; el != nil {
		b := el.Value.(*searchBinding)
		b.authID, b.seen = id, now
		c.lru.MoveToFront(el)
		return
	}
	if len(c.byKey) >= maxSearchBindings {
		c.remove(c.lru.Back())
	}
	c.byKey[key] = c.lru.PushFront(&searchBinding{key: key, authID: id, seen: now})
}

// Standalone search has no normal usage callback. Never reserve a chat
// selection, renew a chat lease, or infer that a quota window was opened.
func (e *Engine) searchPickLocked(in PickInput, ids []string, now time.Time) PickResult {
	ids = withoutDrained(ids, e.accounts)
	if len(ids) == 0 {
		return PickResult{Rejected: true, Kind: "drained"}
	}
	usable := func(id string) bool {
		return slices.Contains(ids, id) && !e.accounts[id].exhausted(now)
	}
	var key, from string
	if in.Scope != "" && in.SessionID != "" {
		key = SessionKey(in.Scope, in.SessionID)
		if el := e.searches.byKey[key]; el != nil {
			b := el.Value.(*searchBinding)
			if !b.seen.Add(e.cfg.SessionTTL).After(now) {
				e.searches.remove(el)
			} else if usable(b.authID) {
				e.searches.bind(key, b.authID, now)
				return PickResult{Handled: true, AuthID: b.authID, Kind: KindSearchSticky}
			} else {
				from = b.authID
			}
		}
	}

	d := Decision{At: now, Kind: KindSearch, Model: in.Model, Session: shortKey(key), FromAuthID: from}
	if from != "" {
		d.Kind = KindSearchRebind
	}
	if key != "" {
		chat := e.sessions[SessionKey(in.Scope, "codex:"+in.SessionID)]
		if chat != nil && e.sessionActive(chat, now) && usable(chat.AuthID) {
			d.AuthID, d.DecidedBy, d.Reason = chat.AuthID, "chat", "沿用同一会话的对话账号，独立绑定搜索"
		}
	}
	if d.AuthID == "" {
		d.Ranking, d.DecidedBy = e.rankLocked(ids, e.loadsLocked(now), now)
		d.AuthID = d.Ranking[0].AuthID
		d.Reason = "独立搜索，" + rankingReason(d.Ranking, d.DecidedBy)
	}
	if key == "" {
		d.Reason += "（缺少调用方或搜索 ID，不建立绑定）"
	} else if usable(d.AuthID) {
		e.searches.bind(key, d.AuthID, now)
	} else {
		// Preserve CPA's last-resort candidate behavior, without making
		// a known exhausted account sticky.
		d.Reason += "（候选额度均已用尽，仅本次使用）"
		d.Kind, d.FromAuthID = KindSearch, ""
	}
	e.logLocked(d)
	return PickResult{Handled: true, AuthID: d.AuthID, Kind: d.Kind}
}
