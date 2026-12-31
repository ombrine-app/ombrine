package engine

import (
	"bytes"
	"context"
	"fmt"
	htmltemplate "html/template"
	"math"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"browser/contentblock"
	"browser/css"
	"browser/dom"
	"browser/internal/geom"
	"browser/internal/i18n"
	"browser/js"
)

// about:inspect, the console for people (suggestion #18).
//
// A small, read-mostly companion to the MCP tools, built on the same
// agent recorder: the console log (levels, uncaught errors with their
// stacks), the network log (status, type, size, timing, requests refused
// by the content blocker with the deciding rule, CSP refusals), the
// element chosen with "Inspect" in the page's context menu (path,
// attributes, box model, computed style), Web Storage and a JavaScript input that
// evaluates in the inspected page.
//
// The page is an internal page of its own tab, bound to the inspected tab
// by the view parameter tab=<id> (ids come from the UI's
// Config.Inspect). It acts only through the internal-page channel
// (internalchannel.go): no script, opaque origin, not reachable from web
// content (policy.go), actions only from trusted input with a user
// gesture. Everything taken from the inspected page is rendered as text
// by html/template after control and bidi characters are removed. The
// inspected page is never touched synchronously: snapshots and
// evaluations run on its own loop and come back as tasks of this page, so
// a hung or hostile page cannot stall the console. Console evaluation
// shares the agent execution path, with an additional document and pause
// check and detached previews in place of the agent JSON serializer.

// InspectHost connects about:inspect to the browser's tabs (Config.Inspect,
// set by the UI). Called on the about:inspect page's loop goroutine: it
// must be fast and goroutine-safe and must not call into that page.
type InspectHost interface {
	// InspectTab returns the inspectable tab with this id, nil if there is
	// none (closed, or not one this window may inspect).
	InspectTab(id string) InspectTarget
}

// InspectTarget is an inspected tab: its current page and the recorder
// that observes it (package agent). Methods are goroutine-safe.
type InspectTarget interface {
	// Page is the tab's current engine page (nil while it has none).
	Page() *Page
	// Console returns the newest max console entries with Seq > since,
	// oldest first.
	Console(since int64, max int) []InspectConsoleEntry
	// Network returns the recorded requests, oldest first (no headers).
	Network() []InspectRequest
	// Request returns one request with its headers.
	Request(id int64) (InspectRequest, bool)
	// Clear empties the console and/or network log.
	Clear(console, network bool)
}

// InspectConsoleEntry is one console message (agent.ConsoleEntry).
type InspectConsoleEntry struct {
	Details *InspectConsoleDetails
	Seq     int64
	Time    time.Time
	Level   string // log, info, warn, error, debug
	Text    string // uncaught errors: "Uncaught ..." plus stack lines
	Error   bool   // an uncaught exception or unhandled rejection
	Nav     int64  // navigation counter when it was logged
}

// InspectRequest is one request (agent.NetEntry).
type InspectRequest struct {
	ID                      int64
	Start                   time.Time
	Duration                time.Duration
	Done                    bool
	Method, URL, Dest       string
	Initiator               string
	Status                  int
	StatusText, MIME, Proto string
	FromCache, Streamed     bool
	Streaming               bool // response headers received, body still arriving
	Size                    int64
	Err                     string
	Blocked                 bool // refused by the content blocker
	Redirects               []string
	ReqHeaders, RespHeaders http.Header
	Nav                     int64
	Settling                bool // stream metadata has not arrived yet
	Incomplete              bool // a stream ended before all bytes arrived
	Timing                  *InspectTiming
	Source                  InspectResponseSource
	// Copy as cURL (inspectcurl.go); filled with the details only.
	Curl *InspectCurl
}

// InspectCurl is what the recorder kept of a request beyond the MCP
// fields, for "Copy as cURL" (nil: no longer kept, older requests).
type InspectCurl struct {
	Body       []byte // the request body; shorter than BodySize when not kept whole
	BodySize   int64  // bytes of the request body sent
	URL        string // the whole URL ("" when the recorder could not keep it)
	URLClipped bool   // InspectRequest.URL was cut
	HdrClipped bool   // ReqHeaders were cut
	Referer    string // the Referer the loader sent (before redirects)
	CookieSite string // site for cookies: the top-level or initiator URL
	TopNav     bool   // a top-level navigation (SameSite=Lax cookies go)
	NoCookies  bool   // credentials "omit", or "same-origin" across origins
}

func init() {
	channelPages["inspect"] = (*Page).inspectPage
	viewKeys["inspect"] = map[string]bool{"tab": true, "view": true, "level": true, "q": true, "type": true,
		"nq": true, "failed": true, "el": true, "req": true, "all": true, "sq": true, "tool": true}
}

// Bounds of about:inspect.
const (
	inspectMaxRows      = 300              // console rows and requests rendered
	inspectMaxEvals     = 100              // evaluations kept
	inspectMaxPending   = 4                // evaluations running at once
	inspectEvalTimeout  = 10 * time.Second // per evaluation (promises awaited)
	inspectEvalMax      = 64 << 10         // result bytes kept
	inspectSrcMax       = 64 << 10         // source bytes accepted
	inspectSnapTimeout  = 2 * time.Second  // a snapshot of the inspected page
	inspectTickEvery    = time.Second      // live refresh period
	inspectQuietAfter   = 2 * time.Second  // no live refresh this soon after input
	inspectMaxChildren  = 100
	inspectMaxAttrs     = 100
	inspectMaxPath      = 64
	inspectMaxStyleRows = 600
	inspectTextMax      = 8 << 10 // bytes of one console message shown
)

// inspectDoc is the state of an about:inspect document (internalDoc.insp;
// loop goroutine only).
type inspectDoc struct {
	storageEdit   inspectStorageEditor
	databases     inspectDBPanel
	labelEdit     inspectLabelEditor
	ruleEdit      inspectRuleEditor
	accessOrder   bool
	values        inspectValueState
	network       inspectNetworkState
	engineTool    string
	engine        inspectEngineQuery
	gc            inspectGCMonitor
	heap          *js.HeapSummary
	heapBusy      bool
	heapRequest   uint64
	baseline      *inspectMemory
	pause         *js.DebugStep
	pauseID       uint64 // identifies a displayed pause across sessions
	frame         int    // frame selected in the current pause
	pointNames    map[[32]byte]string
	points        []js.DebugBreakpoint
	watches       []string
	pointRevision uint64
	debugError    string
	profile       *inspectProfile
	responsive    *inspectResponsiveSession
	document      uint64 // inspector-local revision of the displayed document
	source        inspectSourceState
	maps          inspectSourceMaps
	debug         *inspectDebug
	step          int
	evals         []inspectEval
	evalSeq       int64
	pending       int
	command       string // unsent Console input while its form is absent
	find          *inspectFindRequest
	snap          inspectSnap
	snapped       bool // a snapshot attempt has finished
	snapBusy      bool
	snapWant      bool          // another snapshot was asked for while one ran
	snapUser      bool          // ... by the user's action
	sig           uint64        // inspectSignature of the last build
	draft         *inspectDraft // latest inline edit awaiting a fresh snapshot
	mark          *inspectMark  // highlight requested by hovering an element link
}

// inspectEval is one evaluation typed in the console.
type inspectEval struct {
	values  []js.DebugPreview
	Seq     int64
	Time    time.Time
	Src     string
	Result  string
	Err     bool
	Pending bool
}

// inspectSnap is what the inspected page reported (on its own loop).
type inspectSnap struct {
	inspectEpoch   uint64
	Access         *inspectAXPanel
	network        InspectNetworkScope
	Engine         *inspectEngineView
	Memory         *inspectMemory
	Profiling      bool
	Spans          []inspectSpan
	Sampled        bool
	Samples        []js.DebugSample
	Responsive     inspectResponsive
	SourcesReady   bool
	DebugReady     bool
	Sources        []inspectSource
	SourcesLimited bool
	page           *Page
	gen            uint64
	commit         uint64 // changes even when Back restores the same docState
	Steps          []js.DebugStep
	Recording      bool
	Answered       bool // false: any data is from the last successful answer
	View           string
	URL            string
	Title          string
	Internal       bool
	Scripting      bool
	Loading        bool
	Storage        []inspectStorageArea // only for Storage and Application
	ElRef          string               // the element view asked about
	El             *inspectElem
	ElErr          string
	ElAll          bool
}

type inspectNodeLink struct {
	Ref, Label string
	Cur        bool
}

type inspectAttr struct{ Name, Value string }

type inspectProp struct{ Name, Value string }

type inspectElem struct {
	LabelText    inspectLabelSnapshot
	Rules        inspectRuleView
	Ref, Label   string
	Path         []inspectNodeLink
	InFrame      bool
	Children     []inspectNodeLink
	MoreChildren int
	Attrs        []inspectAttr
	MoreAttrs    int
	Rendered     bool
	Box          AgentBox
	Style        []inspectProp
	Inline       string
	ReadOnly     bool
	page         *Page // refs belong to this particular Page
}

// inspectInit sets up a new about:inspect document: its state, the first
// snapshot of the inspected page and the live refresh (ipageInit).
func (ds *docState) inspectInit() {
	if ds.ipage == nil || ds.ipage.name != "inspect" || ds.ipage.insp != nil {
		return
	}
	ds.ipage.insp = &inspectDoc{}
	ds.inspectSnapshot(true)
	var tick func()
	tick = func() {
		ds.post("internal-page", func() {
			if ds.unloaded || ds.ipage == nil || ds.ipage.insp == nil {
				return
			}
			if ds.channelOK() && !ds.inspectPause() && !ds.p.hidden && time.Since(ds.lastActivation) >= inspectQuietAfter {
				ds.inspectSnapshot(false)
			}
			time.AfterFunc(inspectTickEvery, tick)
		})
	}
	time.AfterFunc(inspectTickEvery, tick)
}

// inspectState returns the state of the current about:inspect document
// of p, nil while there is none (the first build of a page load).
func (p *Page) inspectState() *inspectDoc {
	ds := p.cur
	if ds == nil || ds.ipage == nil || ds.ipage.name != "inspect" || !ds.channelOK() {
		return nil
	}
	return ds.ipage.insp
}

// inspectView returns the view parameters of ds's URL.
func (ds *docState) inspectView() url.Values {
	view := url.Values{}
	for k, v := range aboutQuery(ds.url) {
		if viewKeys["inspect"][k] {
			view[k] = v
		}
	}
	return view
}

// inspectTarget resolves the tab of view q.
func (p *Page) inspectTarget(q url.Values) InspectTarget {
	id := q.Get("tab")
	if p.cfg.Inspect == nil || id == "" || len(id) > 64 {
		return nil
	}
	return p.cfg.Inspect.InspectTab(id)
}

// inspectSnapshot asks the inspected page for its state (and the element
// of the element view) on its own loop; the answer re-renders this page
// when something changed. One snapshot runs at a time. user marks a
// snapshot the user's own action asked for (its answer does not hold
// input as a live refresh that moved rows does).
func (ds *docState) inspectSnapshot(user bool) {
	if ds.inspectPause() {
		return
	}
	st := ds.ipage.insp
	q := ds.inspectView()
	ref := ""
	view := inspectViewName(q)
	if view == "element" {
		ref = q.Get("el")
	}
	st.keepInspectDraft(ref)
	st.labelEdit.selectRef(ref)
	if st.snapBusy {
		st.snapWant = true
		st.snapUser = st.snapUser || user
		return
	}
	tgt := ds.p.inspectTarget(q)
	var tp *Page
	if tgt != nil {
		tp = tgt.Page()
	}
	all := q.Get("all") == "1"
	// Only a snapshot started after the page applied this edit may
	// release the textarea's dirty value.
	draft := st.draft
	if draft != nil && !draft.applied {
		draft = nil
	}
	profile := st.profile
	debug := st.debug
	dbRequest := st.databases.pending
	accessOrder := st.accessOrder
	engine, prevPage, prevGen, prevCommit := st.engine, st.snap.page, st.snap.gen, st.snap.commit
	var lastCode *inspectCodeView
	if st.snap.Engine != nil {
		lastCode = st.snap.Engine.Code
	}
	st.snapBusy = true
	go func() {
		var s inspectSnap
		var dbResponse *inspectDBResult
		if tp != nil {
			ctx, cancel := context.WithTimeout(context.Background(), inspectSnapTimeout)
			// A timeout can leave the task running. Only publish its
			// result after Do confirms the callback has returned.
			var result inspectSnap
			var storage *inspectAppStorage
			done := tp.Do(ctx, func(d *Doc) {
				defer func() { _ = recover() }()
				result = inspectTake(d, ref, all)
				sameDocument := prevPage == tp && prevGen == result.gen && prevCommit == result.commit
				if view == "accessibility" && !result.Internal {
					result.Access = inspectAccess(d, q.Get("el"), accessOrder)
				}
				if view == "engine" && !result.Internal {
					if !sameDocument {
						engine = inspectEngineQuery{}
						lastCode = nil
					}
					result.Engine = inspectEngineTake(d, inspectTool(q), engine, &result, lastCode)
				}
				if view == "performance" {
					profile.snapshot(&result)
				}
				if debug != nil && debug.page == tp && debug.gen == result.gen && !result.Internal && result.Scripting &&
					(sameDocument || !debug.session.Stopped()) {
					if rt := scriptRuntime(d.ds); rt != nil {
						result.Steps, result.Recording = rt.DebugTrace(&debug.session)
						result.DebugReady = true
					}
				}
				if (view == "sources" || view == "debug" || view == "console" || view == "performance" && (len(result.Spans) > 0 || len(result.Samples) > 0) ||
					view == "network" && q.Get("req") != "" || debug != nil && debug.keep) && !result.Internal {
					result.SourcesReady = true
					result.Sources, result.SourcesLimited = inspectSources(d)
				}
				if view == "memory" && !result.Internal && d.ds != nil {
					m := inspectMemoryUsage(d.ds)
					result.Memory = &m
				}
				if view == "application" && !result.Internal {
					storage = inspectApplication(d, &result)
				}
				if view == "storage" && !result.Internal {
					result.Storage = []inspectStorageArea{
						inspectStorage(d, false), inspectStorage(d, true),
					}
				}
				result.Answered = true
			})
			cancel()
			if done && result.Answered {
				s = result
				if v := s.Engine; v != nil && v.Code != nil && v.Code != lastCode && v.Code.ID >= 1 && v.Code.ID <= len(s.Sources) {
					v.Code.snippets(s.Sources[v.Code.ID-1].Text)
				}
				if storage != nil {
					s.Storage = append(s.Storage, storage.snapshot()...)
					if dbRequest != nil && dbRequest.page == tp && dbRequest.gen == s.gen && prevCommit == s.commit && s.currentDocument() {
						dbResponse = storage.readDB(dbRequest)
					}
				}
			}
		}
		ds.post("internal-page", func() {
			st.snapBusy = false
			if ds.unloaded || ds.ipage == nil || ds.ipage.insp != st {
				return
			}
			if ds.channelOK() && ds.inspectPause() {
				st.snapWant, st.snapUser = false, false
				return
			}
			var current *Page
			if tgt := ds.p.inspectTarget(ds.inspectView()); tgt != nil {
				current = tgt.Page()
			}
			targetChanged := st.snap.page != nil && st.snap.page != current
			if s.page != current || current != nil && s.Answered && !s.currentDocument() {
				s = inspectSnap{}
			}
			documentChanged := targetChanged || s.Answered && s.page != nil &&
				(st.snap.page != s.page || st.snap.gen != s.gen || st.snap.commit != s.commit)
			// A failed refresh says nothing about navigation. Keep the last
			// confirmed state and refuse commands until the target answers.
			if !s.Answered || s.page == nil {
				if targetChanged {
					s = inspectSnap{}
				} else {
					s = st.snap
					s.Answered = false
				}
			} else {
				s.View = view
			}
			if s.Answered && profile != st.profile {
				s.Spans = nil
				s.Profiling = false
				s.Samples = nil
				s.Sampled = false
			}
			if s.Answered && debug != st.debug {
				s.Steps = nil
				s.DebugReady = false
				s.Recording = false
			} else if s.Answered && debug != nil && debug.keep && len(s.Steps) != 0 {
				// Follow new pauses without disturbing manual history browsing.
				n := len(st.snap.Steps)
				if n == 0 || st.snap.Steps[n-1].Sequence != s.Steps[len(s.Steps)-1].Sequence {
					st.step = len(s.Steps) - 1
				}
			}
			if documentChanged {
				ds.resetInspectDocument(s)
			} else if len(st.snap.Sources) != len(s.Sources) {
				st.source.view = nil
			}
			st.snap, st.snapped = s, true
			if s.Answered && view == "application" && inspectViewName(ds.inspectView()) == view {
				st.databases.publish(s, dbResponse)
			}
			if s.Engine != nil && s.Engine.Tool == inspectTool(ds.inspectView()) {
				st.engineTool = s.Engine.Tool
			}
			if s.Answered && ds.channelOK() && !ds.p.hidden && s.Engine != nil && s.Engine.Tool == "gc" && inspectTool(ds.inspectView()) == "gc" {
				st.gc.sample(s.Engine.jsBytes)
			}
			if st.snapWant {
				again := st.snapUser
				st.snapWant, st.snapUser = false, false
				ds.inspectSnapshot(again)
			}
			if !ds.channelOK() || !ds.parseDone {
				// (an answer that beats the parse of the page's first
				// HTML: a render now morphs an empty document and its
				// signature hides the change; the next tick renders)
				return
			}
			if sig := ds.inspectSignature(); sig != st.sig {
				ds.inspectRender(user)
			}
			if s.Answered && draft != nil && draft == st.draft && s.ElRef == draft.ref {
				st.draft = nil
				ds.finishInspectDraft(draft)
			}
		})
	}()
}

func (s *inspectSnap) currentDocument() bool {
	if s.page == nil {
		return false
	}
	ds := s.page.running.Load()
	return ds != nil && ds.gen == s.gen && s.page.AgentGeneration() == s.commit
}

// The ordinary snapshot and a pause in the first script of a reload must
// retire exactly the same document-bound state. The new runtime may have
// stopped before the inspector could observe it by any other route.
func (ds *docState) resetInspectDocument(s inspectSnap) {
	st := ds.ipage.insp
	st.cancelFind()
	st.values = inspectValueState{}
	st.command = ""
	st.databases = inspectDBPanel{}
	st.storageEdit.reset()
	st.accessOrder = false
	st.ruleEdit = inspectRuleEditor{}
	st.labelEdit = inspectLabelEditor{}
	for i := range st.evals {
		st.evals[i].values = nil
	}
	st.network = inspectNetworkState{}
	st.clearProfile()
	st.trackDebugger()
	if d := st.debug; d == nil || d.owner == nil || d.page != s.page || d.gen != s.gen || !d.current() || d.session.Stopped() {
		st.clearDebug()
		st.maps = inspectSourceMaps{}
	}
	st.frame = 0
	st.document++
	st.baseline = nil
	st.heap, st.heapBusy = nil, false
	st.watches = nil
	st.source = inspectSourceState{}
	st.engineTool = ""
	st.engine = inspectEngineQuery{}
	st.gc = inspectGCMonitor{}
	st.draft = nil
	ds.clearInspectHover()
	st.clearResponsive()
}

// inspectSignature summarizes what the page would show (the recorder's
// logs, the snapshot, the evaluations), so that a live refresh rebuilds
// it only when something changed.
func (ds *docState) inspectSignature() uint64 {
	st := ds.ipage.insp
	h := newFNV()
	q := ds.inspectView()
	h.str(q.Encode())
	st.snap.Access.signature(h)
	st.ruleEdit.signature(h)
	st.labelEdit.signature(h)
	st.storageEdit.signature(h)
	h.int(int64(st.databases.Revision))
	st.snap.Engine.signature(h, &st.gc)
	if m := st.snap.Memory; m != nil {
		h.str(fmt.Sprint(*m))
	}
	h.bool(st.snap.Profiling, st.snap.Sampled)
	h.int(int64(len(st.snap.Spans)))
	h.int(int64(len(st.snap.Samples)))
	st.snap.Responsive.signature(h)
	h.int(int64(len(st.snap.Steps)))
	if n := len(st.snap.Steps); n > 0 {
		h.int(int64(st.snap.Steps[n-1].Sequence))
	}
	h.bool(st.snap.Recording, st.snap.SourcesLimited, st.snap.SourcesReady, st.snap.DebugReady)
	h.int(int64(len(st.snap.Sources)))
	h.int(int64(st.snap.gen))
	h.int(int64(st.snap.commit))
	h.int(int64(st.document))
	h.int(int64(st.snap.inspectEpoch))
	h.int(int64(st.pointRevision))
	h.bool(st.debug != nil && st.debug.session.Stopped())
	if tgt := ds.p.inspectTarget(q); tgt != nil {
		h.int(1)
		last, errors := inspectConsoleSummary(tgt)
		h.int(int64(errors))
		if inspectViewName(q) == "console" {
			h.int(last)
		}
		if inspectViewName(q) == "network" {
			live := false
			for _, r := range tgt.Network() {
				h.int(r.ID)
				h.bool(r.Done, r.Streaming, r.Settling, r.Incomplete, r.Source != (InspectResponseSource{}))
				h.int(int64(r.Duration))
				h.int(r.Size)
				live = live || !r.Done || r.Streaming
			}
			if live {
				h.int(time.Now().Unix()) // keep unfinished waterfall bars moving
			}
		}
	}
	s := st.snap
	h.str(s.URL)
	h.str(s.Title)
	h.str(s.View)
	h.bool(s.Answered, s.Internal, s.Scripting, s.Loading)
	for _, area := range s.Storage {
		area.editableSignature(h)
		h.str(area.Name)
		h.bool(area.Available)
		h.int(int64(area.Count))
		h.int(int64(len(area.Rows)))
		for _, row := range area.Rows {
			h.str(row.K)
			h.str(row.V)
		}
	}
	h.str(s.ElErr)
	if e := s.El; e != nil {
		h.str(e.Inline)
		e.Rules.signature(h)
		e.LabelText.signature(h)
		h.bool(e.ReadOnly)
		for _, links := range [][]inspectNodeLink{e.Path, e.Children} {
			for _, link := range links {
				h.str(link.Ref)
				h.str(link.Label)
			}
		}
		h.str(fmt.Sprint(e.Box, e.Rendered, len(e.Children), e.MoreChildren, len(e.Path)))
		for _, a := range e.Attrs {
			h.str(a.Name)
			h.str(a.Value)
		}
		for _, p := range e.Style {
			h.str(p.Value)
		}
	}
	for _, e := range st.evals {
		h.int(e.Seq)
		h.bool(e.Pending)
	}
	return h.sum
}

// fnvHash is a tiny FNV-1a accumulator.
type fnvHash struct{ sum uint64 }

func newFNV() *fnvHash { return &fnvHash{sum: 14695981039346656037} }

func (h *fnvHash) byte(b byte) { h.sum = (h.sum ^ uint64(b)) * 1099511628211 }

func (h *fnvHash) str(s string) {
	for i := 0; i < len(s); i++ {
		h.byte(s[i])
	}
	h.byte(0xff)
}

func (h *fnvHash) int(v int64) {
	for i := 0; i < 8; i++ {
		h.byte(byte(v >> (8 * i)))
	}
}

func (h *fnvHash) bool(vs ...bool) {
	for _, v := range vs {
		if v {
			h.byte(1)
		} else {
			h.byte(2)
		}
	}
}

// inspectTake runs on the inspected page's loop: its state and, for ref,
// the element.
func inspectTake(d *Doc, ref string, all bool) (s inspectSnap) {
	ds := d.ds
	if ds == nil {
		return s
	}
	p := ds.p
	s.page, s.gen, s.commit = p, ds.gen, p.AgentGeneration()
	s.inspectEpoch = p.inspectEpoch.Load()
	s.network = inspectNetworkScope(ds)
	s.Responsive = ds.inspectResponsiveSnapshot()
	s.URL = ds.urlString()
	if ds.viewSource {
		s.URL = "view-source:" + s.URL
	}
	s.Title = p.title
	s.Internal = agentInternal(ds)
	s.Scripting = ds.scripting
	s.Loading = p.loading || !ds.loadFired
	s.ElRef, s.ElAll = ref, all
	if ref == "" || s.Internal {
		return s
	}
	n, err := d.AgentResolve(ref)
	if err != nil || n == nil || n.Type != dom.ElementNode {
		s.ElErr = i18n.T("inspectpage.el_gone", "The element is no longer in the page (it was removed, or the page navigated). Right-click an element in the page and choose Inspect.")
		return s
	}
	if eds, err := d.agentElementDoc(n); err != nil || eds == nil {
		s.ElErr = i18n.T("inspectpage.el_cannot", "This element cannot be inspected.")
		return s
	}
	s.El = inspectElement(d, n, all)
	return s
}

// inspectElement describes n for the element view (on its page's loop).
func inspectElement(d *Doc, n *dom.Node, all bool) *inspectElem {
	e := &inspectElem{Ref: d.AgentRef(n), Label: inspectLabel(n), page: d.ds.p}
	e.LabelText = inspectLabelText(d, n)
	// Never write a truncated or sanitized copy back over the real style.
	raw := n.GetAttr("style")
	e.ReadOnly = len(raw) > inspectInlineMax || inspectText(raw, inspectInlineMax) != raw
	if !e.ReadOnly {
		e.Inline = raw
	}
	// path: ancestors through shadow roots and frames, root first
	var path []inspectNodeLink
	ds := d.agentDocOf(n)
	x := n
	for i := 0; x != nil && i < 4*inspectMaxPath; i++ {
		switch x.Type {
		case dom.ElementNode:
			path = append(path, inspectNodeLink{Ref: d.AgentRef(x), Label: inspectLabel(x), Cur: x == n})
			x = x.Parent
			continue
		case dom.DocumentFragmentNode:
			if h := x.ShadowHost(); h != nil {
				path = append(path, inspectNodeLink{Label: "#shadow-root"})
				x = h
				continue
			}
		case dom.DocumentNode:
			if ds != nil && ds.parent != nil && ds.frameEl != nil && !agentInternal(ds.parent) {
				e.InFrame = true
				path = append(path, inspectNodeLink{Label: "#document"})
				x, ds = ds.frameEl, ds.parent
				continue
			}
		}
		break
	}
	for i, j := 0, len(path)-1; i < j; i, j = i+1, j-1 {
		path[i], path[j] = path[j], path[i]
	}
	if len(path) > inspectMaxPath {
		keep := inspectMaxPath / 2
		cut := append(append(append([]inspectNodeLink{}, path[:keep]...), inspectNodeLink{Label: "…"}), path[len(path)-keep:]...)
		path = cut
	}
	e.Path = path
	// children (and a shadow root's)
	addKids := func(parent *dom.Node, prefix string) {
		for c := parent.FirstChild; c != nil; c = c.NextSibling {
			if c.Type != dom.ElementNode {
				continue
			}
			if len(e.Children) >= inspectMaxChildren {
				e.MoreChildren++
				continue
			}
			e.Children = append(e.Children, inspectNodeLink{Ref: d.AgentRef(c), Label: prefix + inspectLabel(c)})
		}
	}
	addKids(n, "")
	if sr := n.ShadowRoot(); sr != nil {
		addKids(sr, "#shadow-root › ")
	}
	if n.TemplateContent != nil {
		addKids(n.TemplateContent, "#content › ")
	}
	for _, a := range n.Attrs {
		if len(e.Attrs) >= inspectMaxAttrs {
			e.MoreAttrs++
			continue
		}
		e.Attrs = append(e.Attrs, inspectAttr{Name: agentClean(a.QualifiedName(), 128), Value: inspectText(a.Value, 4096)})
	}
	props := agentStyleProps
	if all {
		props = css.AllProperties()
	}
	vals, box := d.AgentStyle(n, props)
	e.Box = box
	e.Rendered = !box.Border.Empty() || box.Border.W() > 0 || box.Border.H() > 0
	names := make([]string, 0, len(vals))
	for k := range vals {
		names = append(names, k)
	}
	sort.Strings(names)
	for _, k := range names {
		if len(e.Style) >= inspectMaxStyleRows {
			break
		}
		e.Style = append(e.Style, inspectProp{Name: k, Value: vals[k]})
	}
	e.Rules = inspectRules(d, n, e)
	return e
}

// inspectLabel is a CSS-like label of element n: tag#id.class1.class2.
func inspectLabel(n *dom.Node) string {
	var b strings.Builder
	b.WriteString(strings.ToLower(truncateUTF8(n.LocalName, 256)))
	var id, class string
	for _, a := range n.Attrs[:min(len(n.Attrs), inspectMaxAttrs)] {
		if a.Namespace != "" || a.Prefix != "" {
			continue
		}
		switch a.Name {
		case "id":
			id = strings.TrimSpace(truncateUTF8(a.Value, 256))
		case "class":
			class = truncateUTF8(a.Value, 256)
		}
	}
	if id != "" {
		b.WriteString("#" + id)
	}
	if cls := strings.Fields(class); len(cls) > 0 {
		for i, c := range cls {
			if i == 3 {
				b.WriteString("…")
				break
			}
			b.WriteString("." + c)
		}
	}
	return agentClean(b.String(), 80)
}

// inspectText makes page-chosen text safe to show as text: control
// characters other than newline and tab and bidi formatting characters
// go, invalid UTF-8 becomes U+FFFD, the length is cut at max bytes.
// (HTML escaping is html/template's.)
func inspectText(s string, max int) string {
	cut := false
	if max > 0 && len(s) > max {
		for max > 0 && s[max]&0xC0 == 0x80 {
			max--
		}
		s, cut = s[:max], true
	}
	clean := utf8.ValidString(s)
	for i := 0; clean && i < len(s); i++ {
		if c := s[i]; c < 0x20 && c != '\n' && c != '\t' || c == 0x7f || c >= 0x80 {
			clean = false
		}
	}
	if !clean {
		var b strings.Builder
		for _, r := range s {
			switch {
			case r == '\n' || r == '\t':
			case r == '\r':
				continue
			case r < 0x20 || r >= 0x7f && r < 0xa0:
				continue
			case agentBidiControl(r):
				continue
			}
			b.WriteRune(r) // RuneError for invalid bytes
		}
		s = b.String()
	}
	if cut {
		s += "…"
	}
	return s
}

// inspectViewName normalizes the view parameter.
func inspectViewName(q url.Values) string {
	switch v := q.Get("view"); v {
	case "network", "element", "accessibility", "storage", "debug", "sources", "responsive", "performance", "application", "memory", "engine":
		return v
	}
	return "console"
}

// inspectURL is the about:inspect URL of view q (view parameters only, in
// a fixed order, empty ones left out).
func inspectURL(q url.Values) string {
	var parts []string
	for _, k := range []string{"tab", "view", "tool", "level", "q", "type", "nq", "failed", "el", "req", "all", "sq"} {
		v := lastValue(q[k])
		if k == "tool" && (inspectViewName(q) != "engine" || inspectTool(q) != v) {
			continue
		}
		if k == "view" && v == "console" {
			v = ""
		}
		if v == "" {
			continue
		}
		parts = append(parts, k+"="+url.QueryEscape(v))
	}
	if len(parts) == 0 {
		return "about:inspect"
	}
	return "about:inspect?" + strings.Join(parts, "&")
}

// lastValue is the last of vs ("" for none): a checkbox after its hidden
// "off" input wins.
func lastValue(vs []string) string {
	if len(vs) == 0 {
		return ""
	}
	return vs[len(vs)-1]
}

// ---------------------------------------------------------------------------
// The page

type inspectRow struct {
	Values                       []inspectValueRow
	Location                     string
	ID, Class, Time, Level, Text string
	Multi                        bool
	Eval                         bool
	Src, Result                  string
	Err, Pending, Sep            bool
}

type inspectReqRow struct {
	ID, Class, Status, Method, Type, Size, Time, URL, Note string
	BarLeft, BarWidth, BarLabel                            string
	Live                                                   bool
	N                                                      int64
	Copy                                                   bool // "Copy as cURL" offered (inspectcurl.go)
}

type inspectKV struct{ K, V string }

type inspectStorageArea struct {
	editable  []bool
	Edits     []*inspectStorageEditView
	Databases []inspectDBName
	Name      string
	Available bool
	Count     int
	Rows      []inspectKV
}

// inspectStorage reads only the top document's partition, through the
// same origin checks as AgentStorage. Bound work on the page loop as
// well as the size of the inspector's DOM on every live refresh.
func inspectStorage(d *Doc, session bool) inspectStorageArea {
	a := inspectStorageArea{Name: "localStorage"}
	if session {
		a.Name = "sessionStorage"
	}
	area, err := d.agentStorageArea(session)
	if err != nil {
		return a
	}
	a.Available = true
	a.Count = area.Len()
	budget := 128 << 10
	for i := 0; i < min(a.Count, inspectMaxRows) && budget > 0; i++ {
		k, ok := area.Key(i)
		if !ok {
			break
		}
		v, ok := area.Get(k)
		if !ok {
			continue // another tab removed this key
		}
		row := inspectKV{inspectText(k, inspectTextMax), inspectText(v, inspectTextMax)}
		budget -= len(row.K) + len(row.V)
		a.Rows = append(a.Rows, row)
		a.noteEditable(k, v, row)
	}
	if !d.inspectStorageWritable() {
		clear(a.editable)
	}
	return a
}

type inspectReqDetail struct {
	Panel                 string
	Caller                string
	Views                 bool
	Response              inspectResponseView
	Timings               []inspectKV
	TimingNote            string
	pending               bool
	mime                  string
	source                InspectResponseSource
	N                     int64
	Copy                  bool // "Copy as cURL" offered (inspectcurl.go)
	URL                   string
	General               []inspectKV
	Redirects             []string
	ReqHeaders, RespHdrs  []inspectKV
	Rule, RuleList, Error string
}

type inspectBoxSide struct{ T, R, B, L string }

type inspectBoxView struct {
	M, Bo, P inspectBoxSide
	W, H     string
}

type inspectPageData struct {
	Access *inspectAXPanel
	inspectDebuggerData
	Engine        *inspectEngineView
	Tool          string
	GC            inspectGCPanel
	Heap          *js.HeapSummary
	HeapSize      string
	Memory        []inspectMemoryRow
	Paused        bool
	Breakpoint    bool
	PauseID, Hits uint64
	Locals        []inspectBindingRow
	Performance   inspectPerformanceData
	Responsive    inspectResponsive
	Document      uint64
	Sources       *inspectSourcePanel
	CanOpenSource bool
	TraceLine     int
	Recording     bool
	Step, Total   int
	Trace         js.DebugStep
	Title         string
	Problem       string
	HasTab        bool
	URL           string
	PageTitle     string
	Origin        string
	Busy          bool
	Loading       bool
	View          string
	ErrN          int
	JS            bool
	PhoneUI       bool
	Msg           string

	Storage   []inspectStorageArea
	Databases *inspectDBPanel

	// console
	Command   string
	Visits    uint64
	Level, Q  string
	Rows      []inspectRow
	RowsNote  string
	EvalsBusy bool

	// network
	Type, NQ string
	Failed   bool
	Reqs     []inspectReqRow
	ReqsNote string
	Span     string
	Detail   *inspectReqDetail
	CanHAR   bool

	// element
	El        string
	Elem      *inspectElem
	EditLabel *inspectLabelView
	ElErr     string
	ElWait    bool
	All       bool
	SQ        string
	Style     []inspectProp
	BoxView   *inspectBoxView
	Hidden    int
}

// inspectPage builds about:inspect?tab=ID[&view=...].
func (p *Page) inspectPage(q url.Values, ic *ipCtx) string {
	st := p.inspectState()
	d := inspectPageData{Title: i18n.T("inspectpage.tools", "Developer tools"), View: inspectViewName(q), PhoneUI: p.cfg.PhoneUI}
	// Channel forms may change the view, never the bound tab. Use the
	// document URL's tab even when rendering a rejected action.
	if ic.Action {
		tab := ic.View.Get("tab")
		if st == nil || tab == "" || q.Get("tab") != tab || (q.Has("document") && q.Get("document") != strconv.FormatUint(st.document, 10)) {
			q = ic.View
			d.View = inspectViewName(q)
			ic.Action = false
		}
	}
	tgt := p.inspectTarget(q)
	if ic.Action {
		d.Msg = p.inspectAction(st, tgt, q, ic)
		d.View = inspectViewName(q)
	}
	switch {
	case p.cfg.Inspect == nil:
		d.Problem = i18n.T("inspectpage.no_console", "The console is not available in this window.")
	case q.Get("tab") == "":
		d.Problem = i18n.T("inspectpage.no_tab", "Open the console from the tab you want to inspect: press F12 (or Ctrl+Shift+I), or right-click the page and choose Inspect.")
	case tgt == nil:
		d.Problem = i18n.T("inspectpage.tab_closed", "The inspected tab was closed.")
	}
	if d.Problem != "" {
		return renderInspect(d)
	}
	d.HasTab = true
	var snap inspectSnap
	if st != nil {
		snap = st.snap
		if snap.page != tgt.Page() {
			snap = inspectSnap{}
		}
		d.Document = st.document
		d.Responsive = snap.Responsive
		d.Busy = st.snapped && !snap.Answered && st.pause == nil
	}
	if snap.page != nil {
		d.URL, d.PageTitle = inspectText(snap.URL, 2048), agentClean(snap.Title, 200)
		d.Loading, d.JS = snap.Loading, snap.Scripting
		if u, err := url.Parse(snap.URL); err == nil && (u.Scheme == "http" || u.Scheme == "https") {
			d.Origin = u.Scheme + "://" + agentClean(u.Host, 256)
		} else if err == nil {
			d.Origin = agentClean(u.Scheme+":", 32)
		}
		if snap.Internal {
			d.Problem = i18n.T("inspectpage.internal", "Internal browser pages cannot be inspected.")
		}
		if d.PageTitle != "" {
			d.Title = i18n.T("inspectpage.console_title", "Developer tools — {title}", "title", d.PageTitle)
		}
	}
	if d.Problem != "" {
		return renderInspect(d)
	}
	if st != nil && snap.page != nil {
		st.values.begin()
		st.breakpointData(&d)
		if st.pause != nil {
			st.pauseData(&d)
		}
		if d.Paused || d.View != "console" {
			st.saveConsoleInput(p.cur)
		} else {
			d.Command, d.Visits = st.command, snap.inspectEpoch
		}
		if d.View != "sources" || !snap.SourcesReady {
			st.saveMapInput(p.cur)
		}
	}
	if st != nil {
		// Take the signature before reading the logs. If a request ends
		// mid-render, the next tick must still replace its live bar.
		st.sig = p.cur.inspectSignature()
	}
	var console []InspectConsoleEntry
	if d.View == "console" {
		console = tgt.Console(0, maxInspectConsole)
		_, d.ErrN = inspectLogSummary(console)
	} else {
		_, d.ErrN = inspectConsoleSummary(tgt)
	}
	switch d.View {
	case "engine":
		d.Tool = inspectTool(q)
		if snap.Engine != nil && snap.Engine.Tool == d.Tool && snap.page == tgt.Page() {
			d.Engine = snap.Engine
			if d.Tool == "gc" {
				d.GC = st.gc.panel()
			}
		}
	case "memory":
		if st != nil && snap.Memory != nil {
			d.Memory = snap.Memory.rows(st.baseline)
			d.Heap = st.heap
			if d.Heap != nil {
				d.HeapSize = inspectSize(d.Heap.Bytes)
			}
		}
	case "application":
		if snap.View == d.View {
			d.Storage = snap.Storage
			if st != nil && snap.Answered && snap.currentDocument() {
				d.Databases = &st.databases
			}
			if len(d.Storage) == 0 {
				d.Storage = []inspectStorageArea{{Name: "IndexedDB"}}
			}
		}
	case "performance":
		d.Performance = st.inspectPerformance(snap)
	case "responsive":
	case "sources":
		if st != nil && snap.SourcesReady {
			panel := st.sourcePanel()
			d.Sources = &panel
			if script, line, _ := st.generatedSource(st.source.id, st.source.line, st.source.column); script > 0 && line > 0 {
				for _, pt := range st.points {
					if pt.SourceID == snap.Sources[script-1].SourceID && pt.Line == line && d.Breakpoint {
						d.SelectedPoint = true
						d.SelectedCondition = inspectText(pt.Condition, 256)
						break
					}
				}
			}
		}
	case "debug":
		if d.Paused {
			break
		}
		if st != nil && st.debug != nil && !st.debug.keep {
			d.TraceLine = st.debug.line
		}
		d.Recording = snap.Recording
		d.Total = len(snap.Steps)
		if st != nil && st.step < d.Total {
			d.Step = st.step + 1
			d.Trace = snap.Steps[st.step]
			st.traceData(&d)
		}
	case "storage":
		if snap.View == d.View {
			d.Storage = snap.Storage
			if st != nil {
				d.Storage = st.storageEdit.panel(snap)
			}
		}
	case "network":
		p.inspectNetwork(&d, tgt, tgt.Network(), q)
		d.CanHAR = len(d.Reqs) > 0 && snap.Answered && !snap.Internal && snap.network.current(tgt.Page())
		if st != nil && d.Detail != nil {
			st.networkDetail(&d, tgt, snap)
		}
	case "element":
		inspectElementView(&d, st, snap, q)
	case "accessibility":
		if v := snap.Access; st != nil && v != nil && v.Ref == q.Get("el") && v.Order == st.accessOrder {
			d.Access = v
		}
	default:
		inspectConsoleView(&d, st, console, q)
	}
	return renderInspect(d)
}

// maxInspectConsole is how many console entries the page reads (the
// recorder keeps at most 1000).
const maxInspectConsole = 1000

// Keep recorder traffic out of the samples themselves. Existing embedders
// that supply only InspectTarget still get the same header and refreshes.
func inspectConsoleSummary(tgt InspectTarget) (int64, int) {
	if s, ok := tgt.(interface{ ConsoleSummary() (int64, int) }); ok {
		return s.ConsoleSummary()
	}
	return inspectLogSummary(tgt.Console(0, maxInspectConsole))
}

func inspectLogSummary(entries []InspectConsoleEntry) (last int64, errors int) {
	if n := len(entries); n > 0 {
		last = entries[n-1].Seq
	}
	for i := range entries {
		if entries[i].Level == "error" {
			errors++
		}
	}
	return
}

// Both inspector controls and the browser's Inspect command can switch
// views. Release state that belongs only to the view being left.
func (st *inspectDoc) syncInspectView(q url.Values) {
	if st == nil {
		return
	}
	view := inspectViewName(q)
	if inspectTool(q) != "gc" {
		st.gc = inspectGCMonitor{}
	}
	if view != "engine" {
		st.engine.held = nil
	}
	if view != "network" || !q.Has("req") {
		st.network = inspectNetworkState{}
	}
	if view != "application" {
		st.databases.leave()
	}
	if view != "storage" {
		st.storageEdit.leave()
	}
	if st.find != nil && (view != "element" || q.Get("el") != st.find.ref) {
		st.cancelFind()
	}
	ref := ""
	if view == "element" {
		ref = q.Get("el")
	}
	st.keepInspectDraft(ref)
	st.labelEdit.selectRef(ref)
}

// inspectAction applies a channel action; the result is the toast text.
func (p *Page) inspectAction(st *inspectDoc, tgt InspectTarget, q url.Values, ic *ipCtx) string {
	op := lastValue(q["op"])
	defer func() {
		st.syncInspectView(q)
		ic.NewURL = inspectURL(q)
	}()
	if st != nil {
		st.debugError = ""
		// Only the frozen sources and recorder are available during a
		// pause. Never queue a page action to run after an eventual resume.
		if st.pause != nil {
			switch op {
			case "view", "watch", "debug", "frame", "point", "debugbar", "local", "objects",
				"srcsearch", "srcfile", "srcmatch", "srcline", "srcgoto", "srctrace", "srcmap",
				"filter", "clear", "req", "closereq", "netdetail", "nethar", "reload":
			default:
				return ""
			}
			if lastValue(q["copy"]) != "" {
				return i18n.T("inspectdebug.resume_first", "Resume JavaScript to use this tool.")
			}
		}
	}
	if c := lastValue(q["copy"]); c != "" {
		// "Copy as cURL" buttons (inspectcurl.go), also inside the
		// request table's op=req form
		return p.inspectCopy(st, tgt, c)
	}
	switch op {
	case "engine", "enginerow", "enginecode", "codescript", "codefunction", "enginegc",
		"memory", "responsive", "inspectdb", "storageedit", "srcsearch", "srcfile", "srcmatch", "srcline", "srcgoto",
		"srctrace", "srcmap", "togglecss", "rulecss", "labeltext", "inline", "sel", "eval", "find", "ax":
		if st == nil || !st.snap.Answered || st.snap.Internal || tgt == nil || st.snap.page != tgt.Page() || !st.snap.currentDocument() {
			return ""
		}
	}
	switch op {
	case "engine", "enginerow", "enginecode", "codescript", "codefunction", "enginegc":
		st.engineAction(tgt, q, ic.View)
	case "memory":
		if st != nil && inspectViewName(q) == "memory" {
			switch lastValue(q["cmd"]) {
			case "heap":
				p.inspectHeap(st, tgt)
			case "baseline":
				st.baseline = st.snap.Memory
			case "clear":
				st.baseline = nil
				st.heap, st.heapBusy = nil, false
			}
		}
	case "profile":
		if st != nil && inspectViewName(q) == "performance" {
			st.profileAction(tgt, q, ic.View)
		}
	case "responsive":
		if st != nil && inspectViewName(q) == "responsive" {
			st.responsiveAction(tgt, q)
		}
	case "srcsearch", "srcfile", "srcmatch", "srcline", "srcgoto", "srctrace", "srcmap":
		st.sourceAction(tgt, q)
		if st.debugError != "" {
			return st.debugError
		}
	case "watch", "debug", "frame", "point", "debugbar", "local", "objects":
		if st != nil && tgt != nil && st.snap.page == tgt.Page() && !st.snap.Internal &&
			st.snap.currentDocument() && q.Get("document") == strconv.FormatUint(st.document, 10) &&
			st.acceptsPause(q) && (st.snap.Answered || st.pause != nil) {
			st.handleDebugger(tgt, q, op)
			if st.debugError != "" {
				return st.debugError
			}
		}
	case "view":
		if v := lastValue(q["view"]); v != "" {
			q.Set("view", v)
		}
		if st != nil && q.Get("view") == "engine" && !q.Has("tool") && st.engineTool != "" {
			q.Set("tool", st.engineTool)
		}
		if q.Get("view") != "network" {
			q.Del("req")
		}
	case "filter":
		for _, k := range []string{"level", "q", "type", "nq", "failed", "all", "sq"} {
			if vs, ok := q[k]; ok {
				v := strings.TrimSpace(lastValue(vs))
				if len(v) > 256 {
					v = truncateUTF8(v, 256)
				}
				q.Set(k, v)
			}
		}
	case "clear":
		if tgt != nil {
			switch lastValue(q["what"]) {
			case "network":
				tgt.Clear(false, true)
				q.Del("req")
			default:
				tgt.Clear(true, false)
				if st != nil {
					st.evals = nil
					st.values = inspectValueState{}
				}
			}
		}
	case "reload":
		if tgt != nil {
			if tp := tgt.Page(); tp != nil {
				tp.Reload()
				return i18n.T("inspectpage.reloading", "Reloading the page.")
			}
		}
	case "req":
		if st != nil {
			st.network = inspectNetworkState{}
		}
		if n, err := strconv.ParseInt(lastValue(q["req"]), 10, 64); err == nil && n > 0 {
			q.Set("req", strconv.FormatInt(n, 10))
			q.Set("view", "network")
		} else {
			q.Del("req")
		}
	case "closereq":
		q.Del("req")
	case "netdetail", "nethar":
		return p.inspectNetworkAction(st, tgt, q, ic.View)
	case "togglecss":
		return p.inspectToggleCSS(st, tgt, q)
	case "rulecss":
		return p.inspectEditRule(st, tgt, q, ic.View)
	case "labeltext":
		return p.inspectEditLabel(st, tgt, q, ic.View)
	case "inline":
		return p.inspectInline(st, tgt, q)
	case "sel":
		if ref := lastValue(q["el"]); inspectRefOK(ref) {
			q.Set("el", ref)
			q.Set("view", "element")
		}
	case "ax":
		st.accessAction(q)
	case "inspectdb":
		st.databaseAction(q, ic.View)
	case "storageedit":
		return p.inspectEditStorage(st, tgt, q, ic.View)
	case "eval":
		src := lastValue(q["src"]) // a form value, never a view parameter
		q.Del("src")
		if inspectViewName(q) != "console" || q.Get("document") != strconv.FormatUint(st.document, 10) ||
			q.Get("visits") != strconv.FormatUint(st.snap.inspectEpoch, 10) {
			return ""
		}
		st.command = ""
		return p.inspectEval(st, tgt, src)
	case "find":
		sel := strings.TrimSpace(lastValue(q["sel"]))
		q.Del("sel")
		return p.inspectFind(st, tgt, sel, q)
	}
	if st != nil {
		if ds := p.cur; ds != nil && ds.ipage != nil && ds.ipage.insp == st {
			// a snapshot for the new view (element, all properties)
			ds.post("internal-page", func() {
				if ds.channelOK() && ds.ipage.insp == st {
					ds.inspectSnapshot(true)
				}
			})
		}
	}
	return ""
}

// inspectRefOK checks the syntax of an element ref (e<digits>).
func inspectRefOK(ref string) bool {
	if len(ref) < 2 || len(ref) > 12 || ref[0] != 'e' {
		return false
	}
	for i := 1; i < len(ref); i++ {
		if ref[i] < '0' || ref[i] > '9' {
			return false
		}
	}
	return true
}

func (st *inspectDoc) addEval(ev inspectEval) int64 {
	st.evalSeq++
	ev.Seq, ev.Time = st.evalSeq, time.Now()
	st.evals = append(st.evals, ev)
	if len(st.evals) > inspectMaxEvals {
		st.evals = append([]inspectEval(nil), st.evals[len(st.evals)-inspectMaxEvals:]...)
	}
	return ev.Seq
}

// inspectEval starts the evaluation of src in the inspected page: the
// MCP tool's Page.AgentEval (refuses internal pages and pages whose
// JavaScript is off; script time limit and a 10 s promise wait); the
// result comes back as a task of this page.
func (p *Page) inspectEval(st *inspectDoc, tgt InspectTarget, src string) string {
	if st == nil || tgt == nil {
		return ""
	}
	if strings.TrimSpace(src) == "" {
		return ""
	}
	if len(src) > inspectSrcMax {
		return i18n.T("inspectpage.code_too_long", "The code is too long (at most 64 KiB).")
	}
	if st.pending >= inspectMaxPending {
		return i18n.T("inspectpage.wait_evals", "Wait for the running evaluations to finish.")
	}
	tp := tgt.Page()
	if tp == nil {
		return i18n.T("inspectpage.no_page", "The inspected tab has no page.")
	}
	gen, commit := st.snap.gen, st.snap.commit
	if !st.snap.Answered || st.snap.page != tp || gen == 0 || st.snap.Internal {
		return i18n.T("inspectpage.no_page", "The inspected tab has no page.")
	}
	ds := p.cur
	// A breakpoint may have fired before the next inspector redraw. An
	// ordinary evaluation from the previous view cannot wait behind it.
	visits := st.snap.inspectEpoch
	if st.pause != nil || tp.inspectEpoch.Load() != visits {
		return ""
	}
	seq := st.addEval(inspectEval{Src: inspectText(src, 8192), Pending: true})
	st.pending++
	go func() {
		ctx, cancel := tp.inspectEvalContext(gen)
		r := tp.evalResultForDocument(ctx, src, nil, inspectEvalMax, gen, visits)
		res, err := r.s, r.err
		timedOut := ctx.Err() != nil
		cancel()
		if err != nil {
			res = err.Error()
			if timedOut {
				res = i18n.T("inspectpage.eval_timeout", "The evaluation did not finish within 10 seconds.")
			}
		}
		ds.post("internal-page", func() {
			st.pending--
			for i := range st.evals {
				if st.evals[i].Seq == seq {
					st.evals[i].Pending = false
					if st.snap.page == tp && st.snap.gen == gen && st.snap.commit == commit && st.snap.currentDocument() {
						st.evals[i].values = r.values
					}
					st.evals[i].Result = inspectText(res, inspectEvalMax)
					st.evals[i].Err = err != nil
				}
			}
			if ds.channelOK() && ds.ipage.insp == st {
				ds.inspectRender(true)
			}
		})
	}()
	return ""
}

type inspectFindRequest struct {
	ref    string // selection in effect when the search began
	cancel context.CancelFunc
}

func (st *inspectDoc) cancelFind() {
	if st.find != nil {
		st.find.cancel()
		st.find = nil
	}
}

// Only the latest search in the same Element selection and document can
// select a result. A delayed reply must never navigate back to an old view.
func (p *Page) inspectFind(st *inspectDoc, tgt InspectTarget, sel string, q url.Values) string {
	if st == nil || tgt == nil || inspectViewName(q) != "element" || q.Get("ref") != q.Get("el") ||
		q.Get("document") != strconv.FormatUint(st.document, 10) || q.Get("epoch") != strconv.FormatUint(st.snap.inspectEpoch, 10) {
		return ""
	}
	st.cancelFind()
	if sel == "" {
		return ""
	}
	if len(sel) > 1024 {
		return i18n.T("inspectpage.sel_too_long", "The selector is too long.")
	}
	tp := tgt.Page()
	if tp == nil || tp != st.snap.page || !st.snap.currentDocument() || tp.inspectEpoch.Load() != st.snap.inspectEpoch {
		return ""
	}
	ds, doc, gen, commit, epoch := p.cur, st.document, st.snap.gen, st.snap.commit, st.snap.inspectEpoch
	ctx, cancel := context.WithTimeout(context.Background(), inspectSnapTimeout)
	req := &inspectFindRequest{ref: q.Get("el"), cancel: cancel}
	st.find = req
	go func() {
		defer cancel()
		// Page.Do may time out with its callback still running. Only
		// publish the callback's variables after a completed Do.
		var found, problem string
		ok := tp.Do(ctx, func(d *Doc) {
			defer func() { _ = recover() }()
			if ctx.Err() != nil || d.ds == nil || d.ds.gen != gen || tp.AgentGeneration() != commit ||
				tp.inspectEpoch.Load() != epoch || agentInternal(d.ds) {
				return
			}
			nodes, err := d.AgentQuery(sel, 1)
			switch {
			case err != nil:
				problem = i18n.T("inspectpage.bad_selector", "Invalid selector: {err}", "err", agentClean(err.Error(), 200))
			case len(nodes) == 0:
				problem = i18n.T("inspectpage.no_match", "No element matches {sel}.", "sel", agentClean(sel, 200))
			default:
				found = d.AgentRef(nodes[0])
			}
		})
		var ref, msg string
		if ok && ctx.Err() == nil {
			ref, msg = found, problem
		} else {
			msg = i18n.T("inspectpage.no_answer", "The page did not answer.")
		}
		ds.post("internal-page", func() {
			if !ds.channelOK() || ds.ipage.insp != st || st.find != req {
				return
			}
			st.find = nil
			view := ds.inspectView()
			current := p.inspectTarget(view)
			if st.document != doc || st.pause != nil || current == nil || current.Page() != tp || st.snap.page != tp ||
				st.snap.commit != commit || !st.snap.currentDocument() || tp.inspectEpoch.Load() != epoch ||
				inspectViewName(view) != "element" || view.Get("el") != req.ref {
				return
			}
			if ref != "" {
				view.Set("el", ref)
				st.syncInspectView(view)
				ds.ipageReplaceURL(inspectURL(view))
				ds.inspectSnapshot(true)
				return
			}
			if msg != "" {
				ds.inspectToast(msg)
			}
		})
	}()
	return ""
}

// inspectRender rebuilds the page in place. A live refresh (user false)
// keeps an earlier toast and holds input a moment when rows moved
// (channelInputOK); the answer to the user's own action does neither
// hold input nor drop the action's toast.
func (ds *docState) inspectRender(user bool) {
	if !user {
		ds.ipageRender(&ipCtx{Tick: true}, nil)
		return
	}
	toast := ds.doc.GetElementByID("toast")
	if toast != nil && toast.Parent != nil {
		toast.Parent.RemoveChild(toast)
	}
	ds.ipageRender(&ipCtx{}, nil)
	if toast != nil && ds.doc.GetElementByID("toast") == nil {
		if b := ds.doc.Body(); b != nil {
			b.AppendChild(toast)
		}
	}
}

// inspectToast shows msg in the page's toast (an answer that came back
// after the action).
func (ds *docState) inspectToast(msg string) {
	b := ds.doc.Body()
	if b == nil {
		return
	}
	if old := ds.doc.GetElementByID("toast"); old != nil && old.Parent != nil {
		old.Parent.RemoveChild(old)
	}
	t := ds.doc.CreateElement("div")
	t.SetAttribute("id", "toast")
	t.SetAttribute("class", "toast")
	t.SetAttribute("role", "status")
	t.AppendChild(ds.doc.CreateTextNode(msg))
	b.AppendChild(t)
	ds.ipageToast()
	ds.p.dirty = true
}

// inspectConsoleView fills the console view: messages (newest first)
// with the evaluations interleaved by time.
func inspectConsoleView(d *inspectPageData, st *inspectDoc, console []InspectConsoleEntry, q url.Values) {
	d.Level = q.Get("level")
	switch d.Level {
	case "error", "warn", "info", "debug", "errors":
	default:
		d.Level = ""
	}
	d.Q = agentClean(q.Get("q"), 256)
	ql := strings.ToLower(d.Q)
	keep := func(e InspectConsoleEntry) bool {
		switch d.Level {
		case "errors":
			if !e.Error {
				return false
			}
		case "error", "warn", "info", "debug":
			lv := e.Level
			if lv == "log" {
				lv = "info"
			}
			if lv == "warning" {
				lv = "warn"
			}
			if lv == "trace" {
				lv = "debug"
			}
			if lv != d.Level {
				return false
			}
		}
		return ql == "" || strings.Contains(strings.ToLower(e.Text), ql)
	}
	var evals []inspectEval
	if st != nil {
		evals = st.evals
		d.EvalsBusy = st.pending >= inspectMaxPending
	}
	total, shown := 0, 0
	ci, ei := len(console)-1, len(evals)-1
	lastNav := int64(-1)
	for (ci >= 0 || ei >= 0) && shown < inspectMaxRows {
		if ei >= 0 && (ci < 0 || !evals[ei].Time.Before(console[ci].Time)) {
			e := evals[ei]
			ei--
			if d.Level != "" || ql != "" && !strings.Contains(strings.ToLower(e.Src), ql) {
				continue
			}
			r := inspectRow{ID: "v" + strconv.FormatInt(e.Seq, 10), Class: "ev", Eval: true, Time: e.Time.Format("15:04:05.000"),
				Src: e.Src, Result: e.Result, Err: e.Err, Pending: e.Pending}
			if e.Err {
				r.Class += " l-error"
			}
			if st != nil {
				r.Values = st.values.tree(r.ID, e.values, false)
			}
			d.Rows = append(d.Rows, r)
			shown++
			continue
		}
		e := console[ci]
		ci--
		if !keep(e) {
			continue
		}
		total++
		if lastNav >= 0 && e.Nav != lastNav && d.Level == "" && ql == "" {
			d.Rows = append(d.Rows, inspectRow{ID: "n" + strconv.FormatInt(lastNav, 10), Sep: true})
		}
		lastNav = e.Nav
		lv := e.Level
		switch lv {
		case "warning":
			lv = "warn"
		case "log", "":
			lv = "info"
		}
		text := inspectText(e.Text, inspectTextMax)
		r := inspectRow{ID: "c" + strconv.FormatInt(e.Seq, 10), Class: "l-" + lv, Time: e.Time.Format("15:04:05.000"),
			Level: e.Level, Text: text, Multi: strings.Contains(text, "\n")}
		if e.Error {
			r.Level = "uncaught"
		}
		if inspectIsCSP(e.Text) {
			r.Class += " csp"
			r.Level += " (CSP)"
		}
		if st != nil {
			st.consoleDetails(&r, e.Details)
		}
		d.Rows = append(d.Rows, r)
		shown++
	}
	for ; ci >= 0; ci-- {
		if keep(console[ci]) {
			total++
		}
	}
	if total > shown {
		d.RowsNote = i18n.T("inspectpage.rows_note", "Showing the newest {shown} of {total} messages.", "shown", shown, "total", total)
	}
}

// inspectIsCSP recognizes Content Security Policy refusals (Chromium's
// wording, and the engine's frame-ancestors / X-Frame-Options refusals).
func inspectIsCSP(s string) bool {
	return strings.Contains(s, "Content Security Policy") || strings.Contains(s, "frame-ancestors") ||
		strings.Contains(s, "CSP ")
}

// The timing export and table use the same filters and newest-row cap.
func inspectNetworkRows(d *inspectPageData, reqs []InspectRequest, q url.Values) []InspectRequest {
	d.Type = q.Get("type")
	switch d.Type {
	case "document", "iframe", "script", "style", "image", "font", "fetch", "other":
	default:
		d.Type = ""
	}
	d.NQ = agentClean(q.Get("nq"), 256)
	d.Failed = q.Get("failed") == "1"
	nql := strings.ToLower(d.NQ)
	var bytesIn int64
	blocked, failed := 0, 0
	var sel []InspectRequest
	for _, r := range reqs {
		bytesIn += r.Size
		bad := r.Err != "" || r.Status >= 400
		if r.Blocked {
			blocked++
		} else if bad {
			failed++
		}
		if d.Type != "" && r.Dest != d.Type || d.Failed && !bad || nql != "" && !strings.Contains(strings.ToLower(r.URL), nql) {
			continue
		}
		sel = append(sel, r)
	}
	total := len(sel)
	if len(sel) > inspectMaxRows {
		sel = sel[len(sel)-inspectMaxRows:]
	}
	note := i18n.T("inspectpage.n_requests", "{n, plural, one {# request} other {# requests}}", "n", len(reqs)) + " · " +
		i18n.T("inspectpage.received", "{size} received", "size", inspectSize(bytesIn))
	if blocked > 0 {
		note += " · " + i18n.T("inspectpage.n_blocked", "{n} blocked", "n", blocked)
	}
	if failed > 0 {
		note += " · " + i18n.T("inspectpage.n_failed", "{n} failed", "n", failed)
	}
	if total > len(sel) {
		note += " · " + i18n.T("inspectpage.reqs_newest", "showing the newest {shown} of {total}", "shown", len(sel), "total", total)
	}
	d.ReqsNote = note
	return sel
}

// inspectNetwork fills the network view.
func (p *Page) inspectNetwork(d *inspectPageData, tgt InspectTarget, reqs []InspectRequest, q url.Values) {
	sel := inspectNetworkRows(d, reqs, q)
	rules := p.inspectRules(tgt, reqs)
	now := time.Now()
	first, span := inspectWaterfall(sel, now)
	if !first.IsZero() {
		d.Span = inspectDur(span)
	}
	percent := func(dur time.Duration) string {
		return strconv.FormatFloat(100*float64(dur)/float64(max(1, span)), 'f', 3, 64)
	}
	for _, r := range sel {
		row := inspectReqRow{ID: "r" + strconv.FormatInt(r.ID, 10), N: r.ID, Method: agentClean(r.Method, 16), Type: r.Dest,
			URL: agentClean(r.URL, 2048), Copy: inspectCopyOK(r)}
		switch {
		case r.Blocked:
			row.Status, row.Class = i18n.T("inspectpage.st_blocked", "blocked"), "blocked"
			if ru, ok := rules[r.URL]; ok {
				row.Note = i18n.T("inspectpage.blocked_rule", "Blocked by the content blocker, rule {rule}", "rule", ru[0])
				if ru[1] != "" {
					row.Note += " (" + ru[1] + ")"
				}
			} else {
				row.Note = i18n.T("inspectpage.blocked", "Blocked by the content blocker")
			}
		case r.Err != "":
			row.Status, row.Class = i18n.T("inspectpage.st_failed", "failed"), "failed"
			row.Note = agentClean(r.Err, 300)
			if inspectIsCSP(r.Err) {
				row.Class += " csp"
			}
		case !r.Done:
			row.Status, row.Class = i18n.T("inspectpage.st_pending", "pending"), "pending"
		default:
			row.Status = strconv.Itoa(r.Status)
			if r.Status >= 400 {
				row.Class = "failed"
			}
			if r.FromCache {
				row.Status = i18n.T("inspectpage.st_cache", "{status} (cache)", "status", row.Status)
			}
		}
		if r.Done && r.Err == "" {
			row.Size = inspectSize(r.Size)
		}
		elapsed := r.elapsed(now)
		if r.Done || !r.Start.IsZero() {
			row.Time = inspectDur(elapsed)
		}
		if !r.Start.IsZero() {
			offset := r.Start.Sub(first)
			row.Live = !r.Done || r.Streaming
			row.BarLeft, row.BarWidth = percent(offset), percent(elapsed)
			row.BarLabel = "+" + inspectDur(offset) + " → +" + inspectDur(offset+elapsed)
		}
		d.Reqs = append(d.Reqs, row)
	}
	if n, err := strconv.ParseInt(q.Get("req"), 10, 64); err == nil && n > 0 {
		if r, ok := tgt.Request(n); ok {
			d.Detail = inspectDetail(r, rules, now)
		}
	}
}

// Scale the visible rows together, so filtering or dropping older
// requests also zooms the timeline. Use a single end time for unfinished
// requests, including streaming responses with headers already received.
func inspectWaterfall(visible []InspectRequest, now time.Time) (first time.Time, span time.Duration) {
	var last time.Time
	for _, r := range visible {
		if r.Start.IsZero() {
			continue
		}
		if first.IsZero() || r.Start.Before(first) {
			first = r.Start
		}
		if end := r.Start.Add(r.elapsed(now)); end.After(last) {
			last = end
		}
	}
	return first, last.Sub(first)
}

func (r InspectRequest) elapsed(now time.Time) time.Duration {
	if (!r.Done || r.Streaming) && !r.Start.IsZero() {
		return max(0, now.Sub(r.Start))
	}
	return r.Duration
}

// inspectRules maps the URLs the content blocker refused, from the
// inspected page's request log (about:blocked), to [rule, list].
func (p *Page) inspectRules(tgt InspectTarget, reqs []InspectRequest) map[string][2]string {
	any := false
	for _, r := range reqs {
		if r.Blocked {
			any = true
			break
		}
	}
	tp := tgt.Page()
	if !any || tp == nil {
		return nil
	}
	svc := tp.contentBlocker()
	id := tp.ContentBlockLogID()
	if svc == nil || id == 0 {
		return nil
	}
	pg := svc.PageByID(id)
	if pg == nil {
		return nil
	}
	entries, _ := pg.Log()
	out := map[string][2]string{}
	for _, e := range entries {
		if e.Action == contentblock.ActionBlocked || e.Action == contentblock.ActionRedirected {
			out[e.URL] = [2]string{cbSafeText(e.Rule, 512), cbSafeText(ContentListName(e.List), 128)}
		}
	}
	return out
}

// inspectDetail describes one request.
func inspectDetail(r InspectRequest, rules map[string][2]string, now time.Time) *inspectReqDetail {
	dt := &inspectReqDetail{N: r.ID, URL: agentClean(r.URL, 4096), Copy: inspectCopyOK(r)}
	dt.pending, dt.mime, dt.source = !r.Done || r.Streaming || r.Settling, r.MIME, r.Source
	if dt.mime == "" {
		dt.mime = r.RespHeaders.Get("Content-Type")
	}
	dt.Timings, dt.TimingNote = inspectPhaseRows(r, now)
	add := func(k, v string) {
		if v != "" {
			dt.General = append(dt.General, inspectKV{k, v})
		}
	}
	add(i18n.T("inspectpage.k_method", "Method"), agentClean(r.Method, 16))
	if r.Done && r.Err == "" {
		add(i18n.T("inspectpage.k_status", "Status"), strings.TrimSpace(strconv.Itoa(r.Status)+" "+agentClean(r.StatusText, 100)))
	}
	add(i18n.T("inspectpage.k_type", "Type"), r.Dest)
	add(i18n.T("inspectpage.k_content_type", "Content type"), agentClean(r.MIME, 200))
	add(i18n.T("inspectpage.k_protocol", "Protocol"), agentClean(r.Proto, 32))
	add(i18n.T("inspectpage.k_initiator", "Initiator"), agentClean(r.Initiator, 1024))
	add(i18n.T("inspectpage.k_started", "Started"), r.Start.Format("15:04:05.000"))
	if r.Done || !r.Start.IsZero() {
		add(i18n.T("inspectpage.k_duration", "Duration"), inspectDur(r.elapsed(now)))
	}
	if r.Done && r.Err == "" {
		add(i18n.T("inspectpage.k_size", "Size"), inspectSize(r.Size))
	}
	if r.FromCache {
		add(i18n.T("inspectpage.k_cache", "Cache"), i18n.T("inspectpage.from_cache", "served from the HTTP cache"))
	}
	for _, u := range r.Redirects {
		dt.Redirects = append(dt.Redirects, agentClean(u, 1024))
	}
	dt.ReqHeaders = inspectHeaders(r.ReqHeaders)
	dt.RespHdrs = inspectHeaders(r.RespHeaders)
	if r.Err != "" {
		dt.Error = agentClean(r.Err, 512)
	}
	if r.Blocked {
		if ru, ok := rules[r.URL]; ok {
			dt.Rule, dt.RuleList = ru[0], ru[1]
		}
	}
	return dt
}

func inspectHeaders(h http.Header) []inspectKV {
	if len(h) == 0 {
		return nil
	}
	keys := make([]string, 0, len(h))
	for k := range h {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var out []inspectKV
	for _, k := range keys {
		for _, v := range h[k] {
			if len(out) >= 200 {
				return out
			}
			out = append(out, inspectKV{agentClean(k, 256), agentClean(v, 2048)})
		}
	}
	return out
}

// inspectElementView fills the element view from the snapshot.
func inspectElementView(d *inspectPageData, st *inspectDoc, snap inspectSnap, q url.Values) {
	d.Visits = snap.inspectEpoch
	d.El = q.Get("el")
	if !inspectRefOK(d.El) {
		d.El = ""
	}
	d.All = q.Get("all") == "1"
	d.SQ = agentClean(q.Get("sq"), 256)
	if d.El == "" {
		return
	}
	if !snap.Answered || snap.ElRef != d.El {
		d.ElWait = true
		return
	}
	if snap.ElErr != "" {
		d.ElErr = snap.ElErr
		return
	}
	e := snap.El
	if e == nil {
		d.ElWait = true
		return
	}
	d.Elem = st.ruleEdit.view(e)
	d.EditLabel = st.labelEdit.view(e)
	sql := strings.ToLower(d.SQ)
	for _, p := range e.Style {
		if sql != "" && !strings.Contains(p.Name, sql) && !strings.Contains(strings.ToLower(p.Value), sql) {
			d.Hidden++
			continue
		}
		d.Style = append(d.Style, p)
	}
	if e.Rendered {
		b := e.Box
		side := func(outer, inner geom.Rect) inspectBoxSide {
			return inspectBoxSide{T: inspectNum(inner.Min.Y - outer.Min.Y), R: inspectNum(outer.Max.X - inner.Max.X),
				B: inspectNum(outer.Max.Y - inner.Max.Y), L: inspectNum(inner.Min.X - outer.Min.X)}
		}
		d.BoxView = &inspectBoxView{M: side(b.Margin, b.Border), Bo: side(b.Border, b.Padding), P: side(b.Padding, b.Content),
			W: inspectNum(b.Content.W()), H: inspectNum(b.Content.H())}
	}
}

func inspectNum(v float64) string {
	v = math.Round(v*100) / 100
	if v == 0 || math.IsNaN(v) || math.IsInf(v, 0) {
		return "0"
	}
	return strconv.FormatFloat(v, 'f', -1, 64)
}

func inspectSize(n int64) string {
	switch {
	case n < 1024:
		return strconv.FormatInt(n, 10) + " B"
	case n < 1<<20:
		return strconv.FormatFloat(float64(n)/1024, 'f', 1, 64) + " KiB"
	}
	return strconv.FormatFloat(float64(n)/(1<<20), 'f', 1, 64) + " MiB"
}

func inspectDur(d time.Duration) string {
	if d > 0 && d < time.Millisecond {
		return strconv.FormatFloat(float64(d)/float64(time.Millisecond), 'f', 2, 64) + " ms"
	}
	if d < time.Second {
		return strconv.FormatInt(d.Milliseconds(), 10) + " ms"
	}
	return strconv.FormatFloat(d.Seconds(), 'f', 2, 64) + " s"
}

func renderInspect(d inspectPageData) string {
	var buf bytes.Buffer
	if err := inspectTemplate.Execute(&buf, d); err != nil {
		return errorPageHTML("about:inspect", err)
	}
	return buf.String()
}

// ---------------------------------------------------------------------------
// "Inspect" in the page's context menu

// ContextInspect calls fn (on the page goroutine) with the element ref
// ("e<N>", as the MCP tools use) of the element under the pointer of
// context menu id, "" if there is none (any more) or it is in an internal
// page. Goroutine-safe; fn must not block.
func (p *Page) ContextInspect(id uint64, fn func(ref string)) {
	if fn == nil {
		return
	}
	ok := p.post("user-interaction", func() {
		for _, ds := range p.allDocs() {
			if ds.ctxMenu.id != id || id == 0 || !ds.current() {
				continue
			}
			n := ds.ctxMenu.target
			for n != nil && n.Type != dom.ElementNode {
				n = n.Parent
			}
			if n == nil || !n.IsConnected() || n.OwnerDocument != ds.doc || agentInternal(ds) {
				break
			}
			fn((&Doc{ds: p.cur}).AgentRef(n))
			return
		}
		fn("")
	})
	if !ok {
		fn("")
	}
}

// ---------------------------------------------------------------------------
// Template

const inspectBoxModelHTML = `<div class="bm" aria-label="{{T "inspectpage.box_model_aria" "Box model in CSS pixels"}}"><div class="bx m"><span class="lbl">margin</span>{{.M.T}}<div class="mid"><span>{{.M.L}}</span><div class="bx b"><span class="lbl">border</span>{{.Bo.T}}<div class="mid"><span>{{.Bo.L}}</span><div class="bx p"><span class="lbl">padding</span>{{.P.T}}<div class="mid"><span>{{.P.L}}</span><div class="ct">{{.W}} × {{.H}}</div><span>{{.P.R}}</span></div>{{.P.B}}</div><span>{{.Bo.R}}</span></div>{{.Bo.B}}</div><span>{{.M.R}}</span></div>{{.M.B}}</div></div>`

const inspectCSS = `
body{background:#fff}
header.ih{display:block;padding:7px 12px}
header.ih .tt{display:flex;align-items:baseline;gap:12px;margin:0 4px 6px}
:root body header.ih h1{font-size:14px;line-height:18px;flex:none}
header.ih .u{display:block;min-width:0;flex:1;color:#5f6368;font-size:12px;white-space:nowrap;overflow:hidden;text-overflow:ellipsis}
#performance .timeline{margin:12px 0;overflow:hidden}
#performance .lane{position:relative;height:19px;background:#8882}
#performance .lane span{position:absolute;box-sizing:border-box;min-width:1px;line-height:18px;font:12px/18px monospace;white-space:nowrap;overflow:hidden;background:#92c6ff;color:#12233e;border-right:1px solid #fff}
#performance .lane span.slow{background:#ffbf78;color:#472000}
main.im .bar,main.im .bar div{background:transparent}
#sources .bar{row-gap:6px}
#sources .bar form{max-width:100%;flex-wrap:wrap}
#sources form.trace{width:100%}
#sources select{width:440px;max-width:100%;font-size:13px}
#sources input[name=line]{width:64px}
#sources .find input{min-width:0}
#sources .e{padding:1px 4px;line-height:18px;border:0}
#sources .e .link{max-width:40%;text-align:left;word-break:break-all;font:inherit}
#sources .e .ln{width:6em;text-align:right;padding:0 6px;border-right:1px solid #dadce0}
#sources .current{background:#d3e3fd;color:#041e49}
#debug pre{white-space:pre-wrap;overflow-wrap:anywhere;font-size:13px}
#debug .hint,#debug .bar code,.dbg-pause .note,.dbg-points span,.dbg-points button{overflow-wrap:anywhere}
main.im .bar.dbg-pause{padding:7px 10px;border-left:3px solid #d99000;background:rgba(235,167,28,.12)}
#debug .selected-frame{border-color:#4285f4;background:rgba(66,133,244,.17)}
#debug .dbg-points{margin-top:8px;padding:4px 10px}
#debug .dbg-points .bar{margin:4px 0}
#debug .bar button{max-width:100%;overflow-wrap:anywhere}
#debug section.detail .hint{background:transparent}
#debug .bar code,#debug .bar input{max-width:100%;box-sizing:border-box}
#debug .detail,#debug .hint{width:100%;min-width:0;box-sizing:border-box}
#debug table.kv td.k{white-space:normal;width:24%}
form.tabs{display:flex;flex-wrap:wrap;max-width:none;gap:2px;margin:0}
form.tabs button{font-size:13px;padding:4px 8px;border:1px solid transparent;border-radius:5px;background:transparent;color:#202124;cursor:pointer}
form.tabs button:hover{background:#e8eaed}
form.tabs button.on{background:#d3e3fd;border-color:#d3e3fd;color:#041e49;font-weight:bold}
@media (max-width:880px){
form.tabs{gap:0}
form.tabs button{padding:4px 5px}
}
@media (max-height:360px) and (min-width:660px){
header.ih{padding-top:3px;padding-bottom:3px}
header.ih .tt{margin-bottom:2px}
}
.badge{display:inline-block;min-width:16px;padding:0 4px;border-radius:8px;background:#d93025;color:#fff;font-size:11px;text-align:center}
main.im{max-width:none;padding:8px 16px 32px}
.bar{display:flex;gap:12px;align-items:center;flex-wrap:wrap;margin:8px 0;font-size:13px}
.bar form{display:flex;gap:8px;align-items:center;margin:0}
.bar input[type=text]{font-size:13px;padding:3px 6px;width:220px}
.bar .note{color:#5f6368}
.evalf{display:flex;gap:8px;align-items:center;margin:8px 0 2px;font-family:monospace}
.evalf .pr{color:#1a73e8;font-weight:bold}
.evalf input[type=text]{flex:1;font-family:monospace;font-size:13px;padding:5px 8px}
.hint{color:#5f6368;font-size:12px;margin:2px 0 8px}
.log{border-top:1px solid #e8eaed;font-family:monospace;font-size:12px}
.e{display:flex;gap:10px;align-items:baseline;padding:3px 6px;border-bottom:1px solid #f1f3f4}
.e .t{color:#80868b;flex:none}
.e .lv{flex:none;width:72px;color:#5f6368}
.e pre{margin:0;white-space:pre-wrap;word-break:break-word;flex:1;min-width:0;font:inherit}
.e.l-warn{background:#fef7e0;color:#5c3c00}
.e.l-error{background:#fce8e6;color:#a50e0e}
.e.l-debug{color:#5f6368}
.e.ev{display:block}
.e.ev .in{color:#1a73e8}
.e.ev .out{color:#202124}
.e.ev.l-error .out{color:#a50e0e}
.e.ev .wait{color:#80868b}
.navsep{padding:3px 6px;color:#80868b;font-size:11px;border-bottom:1px solid #dadce0;background:#f8f9fa}
table.net{border-collapse:collapse;width:100%;font-size:12px}
table.net th{text-align:left;color:#5f6368;font-weight:normal;border-bottom:1px solid #dadce0;padding:4px 6px}
table.net td{border-bottom:1px solid #f1f3f4;padding:3px 6px;vertical-align:top}
table.net .num{text-align:right;white-space:nowrap}
table.net td.url{word-break:break-all}
table.net td.url button.link{font-size:12px;color:#202124}
table.net .waterfall{width:24%;min-width:110px}
table.net .scale{display:flex;justify-content:space-between;font-size:11px}
table.net .track{position:relative;background:#edf2fa;height:10px;margin:3px 2px 0 0;border-radius:2px}
table.net .span{position:absolute;height:100%;min-width:2px;background:#1a73e8;border-radius:2px}
table.net tr.failed .span,table.net tr.blocked .span{background:#d93025}
table.net .span.live{background:#b06000}
table.net td.cp{white-space:nowrap;width:1%}
table.net td.cp button.link{font-size:11px}
.vh{position:absolute;width:1px;height:1px;overflow:hidden;clip:rect(0 0 0 0)}
.detail form.copy{margin:10px 0 4px}
table.net tr.blocked td,table.net tr.failed td{color:#a50e0e}
table.net tr.pending td{color:#80868b}
table.net .d{font-size:11px;color:#a50e0e}
.detail{border:1px solid #dadce0;border-radius:8px;padding:8px 14px;margin:10px 0;font-size:12px}
.detail h2{font-size:14px;margin:4px 0 8px;display:flex;justify-content:space-between;gap:12px;word-break:break-all}
.detail h3{font-size:12px;margin:10px 0 4px;color:#5f6368}
#network .bar form[data-apply=change]{max-width:100%;flex-wrap:wrap}
#network form.netviews{align-items:center;gap:4px;margin-bottom:8px}
#network form.netviews input[type=text]{width:5em;font-size:13px}
#network form.netviews button{max-width:100%;overflow-wrap:anywhere}
#network form.netviews button.link{color:#1a73e8}
#network .responsebody{white-space:pre-wrap;overflow-wrap:anywhere;word-break:break-word;margin:8px 0;font-size:13px;line-height:1.4}
#network table.kv td.k{white-space:normal;overflow-wrap:anywhere;word-break:normal;width:27%}
#network table.net tr[aria-current=true] td{background:#edf4ff}
#network .netmeta{display:none}
@media (max-width:660px){
#network table.net .netwide{display:none}
#network table.net .waterfall{width:19%;min-width:60px}
#network table.net td,#network table.net th{padding:4px 3px}
#network .netmeta{display:block;font-size:11px;color:#5f6368;margin-top:3px}
}
table.kv{border-collapse:collapse;font-size:12px;width:100%}
table.kv td{padding:2px 6px;vertical-align:top;border-bottom:1px solid #f1f3f4;word-break:break-all}
table.kv td.k{color:#881280;white-space:nowrap;width:1%;font-family:monospace}
table.kv td.v{font-family:monospace}
#storage table{table-layout:fixed}
#storage th:first-child{width:30%}
#storage td.k,#storage td.v{width:auto;white-space:pre-wrap}
.find{display:flex;gap:8px;margin:8px 0}
.find input[type=text]{flex:1;max-width:420px;font-family:monospace;font-size:13px;padding:3px 6px}
.inline textarea{box-sizing:border-box;width:100%;font:13px monospace;padding:6px;border-radius:4px;border:1px solid #9aa0a6;color:inherit;background:transparent}
.path{display:flex;flex-wrap:wrap;gap:2px;align-items:center;font-family:monospace;font-size:12px;margin:8px 0}
.path button,.kids button{font:inherit;font-family:monospace;font-size:12px;border:1px solid transparent;background:none;color:#881280;padding:1px 4px;border-radius:4px;cursor:pointer}
.path button:hover,.kids button:hover{background:#f1f3f4}
.path button.cur{background:#d3e3fd;color:#041e49}
.path .sep{color:#80868b}
.path span.x{color:#80868b;padding:1px 4px}
.kids{display:flex;flex-wrap:wrap;gap:4px}
section.el h2{font-size:13px;margin:16px 0 6px;color:#202124}
.bm{display:inline-block;font-family:monospace;font-size:11px;text-align:center;margin:4px 0}
.bx{padding:2px 8px;border:1px dashed #9aa0a6}
.bx .lbl{display:block;text-align:left;color:#5f6368;font-size:10px}
.bx .mid{display:flex;align-items:center;gap:8px}
.bx .mid>.bx,.bx .mid>.ct{flex:1}
.bx.m{background:#f9cc9d}
.bx.b{background:#fddd9b;border-style:solid;border-color:#202124}
.bx.p{background:#c3d08b}
.ct{background:#8cb6c0;padding:6px 12px;border:1px solid #80868b}
.small{font-size:12px;color:#5f6368}
@media (prefers-color-scheme: dark){
:root body{background:#202124}
:root header.ih .u,:root .bar .note,:root .hint,:root .e .t,:root .e .lv,:root .small,:root .navsep,:root .detail h3{color:#9aa0a6}
:root form.tabs button{color:#e8eaed}
:root form.tabs button:hover{background:#3c4043}
:root form.tabs button.on{background:#394457;border-color:#394457;color:#d3e3fd}
:root .log,:root .e,:root table.net td,:root table.kv td{border-color:#3c4043}
:root table.net .track{background:#3c4043}
:root table.net .span{background:#8ab4f8}
:root table.net tr.failed .span,:root table.net tr.blocked .span{background:#f28b82}
:root table.net .span.live{background:#fdd663}
:root #network table.net tr[aria-current=true] td{background:#2b384f}
:root #network form.netviews button.link{color:#8ab4f8}
:root #network .netmeta{color:#9aa0a6}
:root table.net th{color:#9aa0a6;border-color:#5f6368}
:root .e.l-warn{background:#3d3120;color:#fdd663}
:root .e.l-error,:root .e.ev.l-error .out{background:#3c1f1e;color:#f28b82}
:root .e.ev .in,:root .evalf .pr{color:#8ab4f8}
:root .e.ev .out,:root table.net td.url button.link{color:#e8eaed}
:root .navsep{background:#292a2d;border-color:#5f6368}
:root table.net tr.blocked td,:root table.net tr.failed td,:root table.net .d{color:#f28b82}
:root .detail{border-color:#5f6368}
:root table.kv td.k,:root .path button,:root .kids button{color:#c58af9}
:root .path button:hover,:root .kids button:hover{background:#3c4043}
:root #sources .current,:root .path button.cur{background:#394457;color:#d3e3fd}
:root section.el h2{color:#e8eaed}
:root .bx{color:#202124}
}
`

var inspectTemplate = lazyTemplate(func() *htmltemplate.Template {
	return htmltemplate.Must(htmltemplate.New("inspect").Funcs(i18n.Funcs()).Parse(`<!DOCTYPE html>
<html lang="{{Lang}}" spellcheck="false"><head><meta charset="utf-8"><title>{{.Title}}</title><style>` + internalCSS + inspectCSS + inspectValueCSS + inspectAccessCSS + inspectDBCSS + inspectEngineCSS + `</style></head><body>
<header class="ih"><div class="tt"><h1>{{T "inspectpage.tools" "Developer tools"}}</h1>{{if .URL}}<span class="u">{{if .PageTitle}}{{.PageTitle}} · {{end}}{{.URL}}{{if .Loading}} {{T "inspectpage.loading" "(loading)"}}{{end}}</span>{{end}}</div>
{{if and .HasTab (not .Problem)}}<form class="tabs" action="about:inspect" method="post" aria-label="{{T "inspectpage.views" "Views"}}"><input type="hidden" name="op" value="view">
<button type="submit" name="view" value="console"{{if eq .View "console"}} class="on" aria-current="page"{{end}}>{{T "inspectpage.console" "Console"}}{{if .ErrN}} <span class="badge" aria-label="{{T "inspectpage.errors_aria" "errors"}}">{{.ErrN}}</span>{{end}}</button>
<button type="submit" name="view" value="network"{{if eq .View "network"}} class="on" aria-current="page"{{end}}>{{T "inspectpage.network" "Network"}}</button>
<button type="submit" name="view" value="element"{{if eq .View "element"}} class="on" aria-current="page"{{end}}>{{T "inspectpage.element" "Element"}}</button>
` + inspectAccessButton + `
<button type="submit" name="view" value="storage"{{if eq .View "storage"}} class="on" aria-current="page"{{end}}>{{T "inspectpage.storage" "Storage"}}</button>
<button type="submit" name="view" value="sources"{{if eq .View "sources"}} class="on" aria-current="page"{{end}}>{{T "inspectpage.sources" "Sources"}}</button>
<button type="submit" name="view" value="debug"{{if eq .View "debug"}} class="on" aria-current="page"{{end}}>{{T "inspectpage.debug" "Debugger"}}</button>
<button type="submit" name="view" value="performance"{{if eq .View "performance"}} class="on" aria-current="page"{{end}}>{{T "inspectpage.performance" "Performance"}}</button>
<button type="submit" name="view" value="application"{{if eq .View "application"}} class="on" aria-current="page"{{end}}>{{T "inspectpage.application" "Application"}}</button>
<button type="submit" name="view" value="memory"{{if eq .View "memory"}} class="on" aria-current="page"{{end}}>{{T "inspectpage.memory" "Memory"}}</button>
` + inspectResponsiveTab + inspectEngineTab + `</form>{{end}}
</header>
<main class="im">
{{if .Problem}}<p class="note">{{.Problem}}</p>{{else}}
{{if .Busy}}<p class="warn">{{T "inspectpage.busy" "The page is not answering (busy or hung). The logs below are still recorded."}}</p>{{end}}
` + inspectPausedBarHTML + `
{{if and .Paused (ne .View "debug") (ne .View "console") (ne .View "network") (ne .View "sources")}}
<p class="hint">{{T "inspectdebug.resume_first" "Resume JavaScript to use this tool."}}</p>{{else}}
{{if eq .View "console"}}<section id="console">
{{if .Paused}}` + inspectLocalHTML + `{{else}}
<form class="evalf" action="about:inspect" method="post"><input type="hidden" name="op" value="eval"><input type="hidden" name="document" value="{{.Document}}"><input type="hidden" name="visits" value="{{.Visits}}"><span class="pr" aria-hidden="true">›</span><input type="text" id="src" data-document="{{.Document}}" name="src" value="{{.Command}}" maxlength="65536" autocomplete="off" spellcheck="false" aria-label="{{T "inspectpage.js_input" "JavaScript to run in the page"}}" placeholder="{{if .JS}}{{T "inspectpage.js_input" "JavaScript to run in the page"}}{{else}}{{T "inspectpage.js_off" "JavaScript is off for this site"}}{{end}}"{{if not .JS}} disabled{{end}}><button type="submit"{{if or (not .JS) .Busy .EvalsBusy}} disabled{{end}}>{{T "inspectpage.run" "Run"}}</button></form>
<p class="hint">{{if .JS}}{{T "inspectpage.js_warning" "Code typed here runs in {origin} with the page's access to your data on that site. Do not paste code you do not understand." "origin" .Origin}}{{else if .PhoneUI}}{{T "inspectpage.js_off_hint_phone" "JavaScript is off for this site. Turn it on in the ⋮ menu to run code here."}}{{else}}{{T "inspectpage.js_off_hint" "JavaScript is off for this site. Turn it on with the JavaScript button in the toolbar to run code here."}}{{end}}</p>
{{end}}
<div class="bar"><form action="about:inspect" method="post" data-apply="change"><input type="hidden" name="op" value="filter">
<select name="level" aria-label="{{T "inspectpage.levels" "Message levels"}}"><option value=""{{if eq .Level ""}} selected{{end}}>{{T "inspectpage.all_levels" "All levels"}}</option><option value="errors"{{if eq .Level "errors"}} selected{{end}}>{{T "inspectpage.uncaught" "Uncaught errors"}}</option><option value="error"{{if eq .Level "error"}} selected{{end}}>{{T "inspectpage.lv_errors" "Errors"}}</option><option value="warn"{{if eq .Level "warn"}} selected{{end}}>{{T "inspectpage.lv_warnings" "Warnings"}}</option><option value="info"{{if eq .Level "info"}} selected{{end}}>{{T "inspectpage.lv_info" "Info"}}</option><option value="debug"{{if eq .Level "debug"}} selected{{end}}>{{T "inspectpage.lv_debug" "Debug"}}</option></select>
<input type="text" name="q" value="{{.Q}}" maxlength="256" placeholder="{{T "inspectpage.filter_msgs" "Filter messages"}}" aria-label="{{T "inspectpage.filter_msgs" "Filter messages"}}"></form>
<form class="inl" action="about:inspect" method="post"><input type="hidden" name="op" value="clear"><button type="submit" class="link" name="what" value="console">{{T "inspectpage.clear_console" "Clear console"}}</button></form>
<form class="inl" action="about:inspect" method="post"><input type="hidden" name="op" value="reload"><button type="submit" class="link">{{T "inspectpage.reload" "Reload page"}}</button></form>
<span class="note">{{T "inspectpage.console_note" "Newest first. Messages are recorded from the moment the console was first opened for this tab."}}{{if .RowsNote}} {{.RowsNote}}{{end}}</span></div>
<div class="log" role="log">{{range .Rows}}{{if .Sep}}<div class="navsep" id="{{.ID}}">{{T "inspectpage.navigated" "Page navigated"}}</div>{{else if .Eval}}<div class="e {{.Class}}" id="{{.ID}}"><pre class="in">› {{.Src}}</pre>{{if .Pending}}<pre class="wait">… {{T "inspectpage.running" "running"}}</pre>{{else}}<pre class="out">‹ {{.Result}}</pre>` + inspectConsoleDetailsHTML + `{{end}}</div>{{else}}<div class="e {{.Class}}" id="{{.ID}}"><span class="t">{{.Time}}</span><span class="lv">{{.Level}}</span><div class="message"><pre>{{.Text}}</pre>` + inspectConsoleDetailsHTML + `</div></div>{{end}}
{{else}}<p class="note">{{T "inspectpage.no_messages" "No messages."}}</p>{{end}}</div>
</section>{{end}}
` + inspectAccessHTML + inspectMemoryHTML + inspectPerformanceHTML + inspectResponsivePanel + inspectSourcesHTML + inspectEngineHTML + `
{{if eq .View "debug"}}<section id="debug">
` + inspectPauseHTML + `
<form class="bar" action="about:inspect" method="post"><input type="hidden" name="op" value="debug"><input type="hidden" name="document" value="{{.Document}}">
<input type="hidden" name="revision" value="{{.PointRevision}}">
{{if .Breakpoint}}` + inspectBreakpointHTML + `
<button type="submit" name="cmd" value="remove">{{if .Multiple}}{{T "inspectdebug.remove_all" "Remove all breakpoints"}}{{else}}{{T "inspectpage.break_remove" "Remove breakpoint"}}{{end}}</button>
{{if not .Marker}}<button type="submit" name="cmd" value="pause">{{T "inspectpage.pause_debug" "Pause at debugger;"}}</button>{{end}}
{{else}}
<button type="submit" name="cmd" value="record"{{if not .JS}} disabled{{end}}>{{T "inspectpage.record" "Record now"}}</button>
<button type="submit" name="cmd" value="wait"{{if not .JS}} disabled{{end}}>{{T "inspectpage.wait_debug" "Record from debugger;"}}</button>
<button type="submit" name="cmd" value="pause"{{if not .JS}} disabled{{end}}>{{T "inspectpage.pause_debug" "Pause at debugger;"}}</button>
<label><input type="checkbox" name="once" value="1"{{if not .JS}} disabled{{end}}> {{T "inspectpage.pause_once" "Pause only once"}}</label>
{{if .Recording}}<button type="submit" name="cmd" value="stop">{{T "inspectpage.stop" "Stop"}}</button>{{end}}
{{end}}
{{if not .Exceptions}}<button type="submit" name="cmd" value="exception"{{if not .JS}} disabled{{end}}>{{T "inspectdebug.exceptions" "Pause on exceptions"}}</button>{{end}}
<button type="submit" name="cmd" value="clear">{{T "inspectpage.clear" "Clear"}}</button>
{{if .Recording}}<span class="note">{{T "inspectpage.recording" "Recording enabled"}}</span>{{end}}
{{if .Breakpoint}}<p class="hint">{{T "inspectpage.break_keep" "While Developer tools is open, breakpoints stay active when you switch panels or reload the same page."}}</p>
{{else}}
<p class="hint">{{if .JS}}{{T "inspectpage.trace_hint" "Capture up to 64 steps without pausing JavaScript. Start a recording, then interact with the page."}}{{else}}{{T "inspectpage.js_off" "JavaScript is off for this site"}}{{end}}</p>
{{if and .TraceLine (not .Total)}}<span class="note">{{if .Recording}}{{T "inspectpage.trace_target" "Trace starts when line {n} runs." "n" .TraceLine}}{{else}}{{T "inspectpage.trace_miss" "No execution recorded for line {n}." "n" .TraceLine}}{{end}}</span>{{end}}
{{end}}
{{if .Total}}<section class="detail">
<button type="submit" name="cmd" value="prev"{{if le .Step 1}} disabled{{end}}>{{T "inspectpage.previous" "Previous"}}</button>
<strong>{{.Step}} / {{.Total}}</strong>
<button type="submit" name="cmd" value="next"{{if ge .Step .Total}} disabled{{end}}>{{T "inspectpage.next" "Next"}}</button>
{{if .CanOpenSource}}<button type="submit" name="cmd" value="source">{{T "inspectpage.open_source" "Open in Sources"}}</button>{{end}}
{{if .Trace.Debugger}}<code>debugger;</code>{{end}}
` + inspectLocationHTML + `<h2>{{T "inspectpage.args" "Arguments"}}</h2><pre>{{.Trace.Arguments}}</pre>
<h2>{{T "inspectpage.stack" "Call stack"}}</h2><pre>{{.Trace.Stack}}</pre></section>{{end}}
</form>{{end}}` + inspectPointListHTML + `</section>{{end}}
{{if or (eq .View "storage") (eq .View "application")}}<section id="storage">
{{range .Storage}}<section class="detail"><h2>{{.Name}}{{if .Available}} ({{.Count}}){{end}}</h2>
{{if not .Available}}<p class="note">{{T "inspectpage.no_storage" "Storage is unavailable for this page."}}</p>
{{else if and .Databases $.Databases}}` + inspectDBHTML + `
{{if lt (len .Databases) .Count}}<p class="small">{{T "inspectpage.storage_limit" "Showing the first {n} entries." "n" (len .Databases)}}</p>{{end}}
{{else if .Rows}}<table class="net kv" aria-label="{{.Name}}"><thead><tr><th>{{T "inspectpage.storage_key" "Key"}}</th><th>{{T "inspectpage.storage_value" "Value"}}</th></tr></thead>
` + inspectStorageRowsHTML + `</table>
{{if lt (len .Rows) .Count}}<p class="small">{{T "inspectpage.storage_limit" "Showing the first {n} entries." "n" (len .Rows)}}</p>{{end}}
{{else}}<p class="note">{{T "inspectpage.storage_empty" "No entries."}}</p>{{end}}</section>
{{else}}{{if not .Busy}}<p class="note">{{T "common.loading" "Loading…"}}</p>{{end}}{{end}}
</section>{{end}}
{{if eq .View "network"}}<section id="network">
<div class="bar"><form action="about:inspect" method="post" data-apply="change"><input type="hidden" name="op" value="filter">
<select name="type" aria-label="{{T "inspectpage.req_type" "Request type"}}"><option value=""{{if eq .Type ""}} selected{{end}}>{{T "inspectpage.all_types" "All types"}}</option><option value="document"{{if eq .Type "document"}} selected{{end}}>{{T "inspectpage.t_documents" "Documents"}}</option><option value="iframe"{{if eq .Type "iframe"}} selected{{end}}>{{T "inspectpage.t_frames" "Frames"}}</option><option value="script"{{if eq .Type "script"}} selected{{end}}>{{T "inspectpage.t_scripts" "Scripts"}}</option><option value="style"{{if eq .Type "style"}} selected{{end}}>{{T "inspectpage.t_styles" "Style sheets"}}</option><option value="image"{{if eq .Type "image"}} selected{{end}}>{{T "inspectpage.t_images" "Images"}}</option><option value="font"{{if eq .Type "font"}} selected{{end}}>{{T "inspectpage.t_fonts" "Fonts"}}</option><option value="fetch"{{if eq .Type "fetch"}} selected{{end}}>{{T "inspectpage.t_fetch" "Fetch and XHR"}}</option><option value="other"{{if eq .Type "other"}} selected{{end}}>{{T "inspectpage.t_other" "Other"}}</option></select>
<input type="text" name="nq" value="{{.NQ}}" maxlength="256" placeholder="{{T "inspectpage.filter_urls" "Filter URLs"}}" aria-label="{{T "inspectpage.filter_urls" "Filter URLs"}}">
<label><input type="hidden" name="failed" value=""><input type="checkbox" name="failed" value="1"{{if .Failed}} checked{{end}}> {{T "inspectpage.failed_only" "Failed and blocked only"}}</label></form>
<form class="inl" action="about:inspect" method="post"><input type="hidden" name="op" value="clear"><button type="submit" class="link" name="what" value="network">{{T "inspectpage.clear" "Clear"}}</button></form>
<form class="inl" action="about:inspect" method="post"><input type="hidden" name="op" value="reload"><button type="submit" class="link">{{T "inspectpage.reload" "Reload page"}}</button></form>
{{if .CanHAR}}<form class="inl" action="about:inspect" method="post"><input type="hidden" name="op" value="nethar"><input type="hidden" name="document" value="{{.Document}}"><button type="submit" class="link" title="{{T "inspectnetwork.har_tip" "Completed same-origin requests in this view. URLs, headers and bodies are omitted."}}">{{T "inspectnetwork.har" "Copy timing HAR"}}</button></form>{{end}}
<span class="note">{{.ReqsNote}}</span></div>
{{with .Detail}}<section class="detail" id="reqdetail" aria-label="{{T "inspectpage.req_details" "Request details"}}"><h2><span>{{.URL}}</span><form class="inl" action="about:inspect" method="post"><input type="hidden" name="op" value="closereq"><button type="submit" class="link">{{T "common.close" "Close"}}</button></form></h2>
` + inspectNetworkDetailHTML + `
{{if not .Panel}}
<table class="kv">{{range .General}}<tr><td class="k">{{.K}}</td><td class="v">{{.V}}</td></tr>{{end}}
{{if .Error}}<tr><td class="k">{{T "inspectpage.k_error" "Error"}}</td><td class="v">{{.Error}}</td></tr>{{end}}
{{if .Rule}}<tr><td class="k">{{T "inspectpage.k_rule" "Blocking rule"}}</td><td class="v">{{.Rule}}{{if .RuleList}} ({{.RuleList}}){{end}}</td></tr>{{end}}</table>
{{if .Redirects}}<h3>{{T "inspectpage.redirects" "Redirects"}}</h3><table class="kv">{{range .Redirects}}<tr><td class="v">{{.}}</td></tr>{{end}}</table>{{end}}
{{if .RespHdrs}}<h3>{{T "inspectpage.resp_headers" "Response headers"}}</h3><table class="kv">{{range .RespHdrs}}<tr><td class="k">{{.K}}</td><td class="v">{{.V}}</td></tr>{{end}}</table>{{end}}
{{if .ReqHeaders}}<h3>{{T "inspectpage.req_headers" "Request headers"}}</h3><table class="kv">{{range .ReqHeaders}}<tr><td class="k">{{.K}}</td><td class="v">{{.V}}</td></tr>{{end}}</table>{{end}}
{{if .Copy}}<form class="copy" action="about:inspect" method="post"><input type="hidden" name="op" value="copy"><button type="submit" name="copy" value="curl:{{.N}}">{{T "inspectpage.copy_curl" "Copy as cURL"}}</button> <button type="submit" name="copy" value="curlcmd:{{.N}}">{{T "inspectpage.copy_curl_cmd" "Copy as cURL (Windows cmd)"}}</button> <button type="submit" name="copy" value="fetch:{{.N}}">{{T "inspectpage.copy_fetch" "Copy as fetch"}}</button>
<p class="small">{{T "inspectpage.copy_warn" "The copy includes your cookies and credentials for the site: share it with care."}}</p></form>{{end}}
{{end}}
</section>{{end}}
<form action="about:inspect" method="post"><input type="hidden" name="op" value="req">
<table class="net"><thead><tr><th>{{T "inspectpage.k_status" "Status"}}</th><th class="netwide">{{T "inspectpage.k_method" "Method"}}</th><th class="netwide">{{T "inspectpage.k_type" "Type"}}</th><th class="num netwide">{{T "inspectpage.k_size" "Size"}}</th><th class="num">{{T "inspectpage.k_time" "Time"}}</th><th class="waterfall">{{T "inspectpage.waterfall" "Waterfall"}}{{if .Span}}<div class="scale"><span>0</span><span>{{.Span}}</span></div>{{end}}</th><th>URL</th><th><span class="vh">{{T "common.copy" "Copy"}}</span></th></tr></thead><tbody>
{{range .Reqs}}<tr id="{{.ID}}"{{if and $.Detail (eq .N $.Detail.N)}} aria-current="true"{{end}}{{if .Class}} class="{{.Class}}"{{end}}><td>{{.Status}}</td><td class="netwide">{{.Method}}</td><td class="netwide">{{.Type}}</td><td class="num netwide">{{.Size}}</td><td class="num">{{.Time}}</td><td>{{if .BarLabel}}<div class="track" role="img" aria-label="{{.BarLabel}}" title="{{.BarLabel}}"><div class="span{{if .Live}} live{{end}}" style="left:{{.BarLeft}}%;width:{{.BarWidth}}%"></div></div>{{end}}</td><td class="url"><button type="submit" class="link" name="req" value="{{.N}}">{{.URL}}</button><span class="netmeta">{{.Method}} · {{.Type}}{{if .Size}} · {{.Size}}{{end}}</span>{{if .Note}}<div class="d">{{.Note}}</div>{{end}}</td><td class="cp">{{if .Copy}}<button type="submit" class="link" name="copy" value="curl:{{.N}}" title="{{T "inspectpage.copy_curl_title" "Copy as cURL (includes your cookies and credentials)"}}" aria-label="{{T "inspectpage.copy_curl" "Copy as cURL"}}">cURL</button>{{end}}</td></tr>
{{else}}<tr><td colspan="8" class="note">{{T "inspectpage.no_requests" "No requests. Requests are recorded from the moment the console was first opened for this tab: reload the page to see them all."}}</td></tr>{{end}}
</tbody></table></form>
</section>{{end}}
{{if eq .View "element"}}<section id="element" class="el">
<form class="find" action="about:inspect" method="post"><input type="hidden" name="op" value="find">
<input type="hidden" name="document" value="{{.Document}}"><input type="hidden" name="epoch" value="{{.Visits}}"><input type="hidden" name="ref" value="{{.El}}">
<input type="text" name="sel" maxlength="1024" autocomplete="off" spellcheck="false" placeholder="{{T "inspectpage.sel_ph" "CSS selector, e.g. main h1"}}" aria-label="{{T "inspectpage.sel_aria" "Find an element by CSS selector"}}"><button type="submit">{{T "inspectpage.find" "Find"}}</button></form>
{{if not .El}}<p class="note">{{T "inspectpage.el_hint" "Right-click an element in the page and choose Inspect, or find one by CSS selector."}}</p>{{end}}
{{if .ElWait}}<p class="note">{{T "inspectpage.el_reading" "Reading the element…"}}</p>{{end}}
{{if .ElErr}}<p class="warn">{{.ElErr}}</p>{{end}}
{{with .Elem}}<form action="about:inspect" method="post"><input type="hidden" name="op" value="sel">
<nav class="path" aria-label="{{T "inspectpage.el_path" "Element path"}}">{{range $i, $p := .Path}}{{if $i}}<span class="sep">›</span>{{end}}{{if $p.Ref}}<button type="submit" name="el" value="{{$p.Ref}}"{{if $p.Cur}} class="cur" aria-current="true"{{end}}>{{$p.Label}}</button>{{else}}<span class="x">{{$p.Label}}</span>{{end}}{{end}}</nav>
<h2>{{T "inspectpage.children" "Children"}}</h2>{{if .Children}}<div class="kids">{{range .Children}}<button type="submit" name="el" value="{{.Ref}}">{{.Label}}</button>{{end}}{{if .MoreChildren}}<span class="small">{{T "inspectpage.and_more" "and {n} more" "n" .MoreChildren}}</span>{{end}}</div>{{else}}<p class="small">{{T "inspectpage.no_children" "No child elements."}}</p>{{end}}
</form>
{{if not .InFrame}}<form class="bar" method="post" action="about:inspect"><input type="hidden" name="op" value="engine"><input type="hidden" name="document" value="{{$.Document}}">
<button type="submit" name="tool" value="layout">{{T "inspectpage.layout_tree" "Layout tree"}}</button>
<button type="submit" name="tool" value="paint">{{T "inspectpage.paint" "Paint"}}</button></form>
<form class="bar" method="post" action="about:inspect"><input type="hidden" name="op" value="view"><button type="submit" name="view" value="accessibility">{{T "inspectax.title" "Accessibility"}}</button></form>{{end}}
<h2><label for="inline-{{.Ref}}">{{T "inspectpage.inline" "Inline CSS (applied as you type)"}}</label></h2>
{{if .ReadOnly}}<p class="note">{{T "inspectpage.read_only" "This style is too long or contains unsupported characters."}}</p>{{else}}
<form class="inline" action="about:inspect" method="post"><input type="hidden" name="op" value="inline"><input type="hidden" name="ref" value="{{.Ref}}">
<textarea id="inline-{{.Ref}}" name="css" data-filter data-inline rows="2" maxlength="16384" autocomplete="off" spellcheck="false">
{{.Inline}}</textarea></form>{{end}}
` + inspectRulesHTML + inspectLabelHTML + `
<h2>{{T "inspectpage.attributes" "Attributes"}}</h2>{{if .Attrs}}<table class="kv">{{range .Attrs}}<tr><td class="k">{{.Name}}</td><td class="v">{{.Value}}</td></tr>{{end}}</table>{{if .MoreAttrs}}<p class="small">{{T "inspectpage.and_more" "and {n} more" "n" .MoreAttrs}}</p>{{end}}{{else}}<p class="small">{{T "inspectpage.no_attributes" "No attributes."}}</p>{{end}}
{{end}}
{{if .Elem}}<h2>{{T "inspectpage.box_model" "Box model"}}</h2>{{with .BoxView}}` + inspectBoxModelHTML + `{{else}}<p class="small">{{T "inspectpage.no_box" "The element is not rendered (no box)."}}</p>{{end}}
<h2>{{T "inspectpage.computed" "Computed style"}}</h2>
<div class="bar"><form action="about:inspect" method="post" data-apply="change"><input type="hidden" name="op" value="filter"><input type="text" name="sq" value="{{.SQ}}" maxlength="256" placeholder="{{T "inspectpage.filter_props" "Filter properties"}}" aria-label="{{T "inspectpage.filter_props" "Filter properties"}}">
<label><input type="hidden" name="all" value=""><input type="checkbox" name="all" value="1"{{if .All}} checked{{end}}> {{T "inspectpage.all_props" "All properties"}}</label></form>{{if .Hidden}}<span class="note">{{T "inspectpage.filtered_out" "{n} filtered out" "n" .Hidden}}</span>{{end}}</div>
<table class="kv">{{range .Style}}<tr><td class="k">{{.Name}}</td><td class="v">{{.Value}}</td></tr>{{end}}</table>{{end}}
</section>{{end}}
{{end}}{{end}}
</main>
{{if .Msg}}<div id="toast" class="toast" role="status">{{.Msg}}</div>{{end}}
</body></html>`))
})
