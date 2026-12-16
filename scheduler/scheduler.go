package scheduler

import (
	"encoding/json"
	"fmt"
	"math/big"
	"slices"
	"sort"
	"strconv"
	"strings"
	"unicode/utf16"
)

// Scheduler holds one validated instance configuration; create multiple
// tasks from it. No network, timer, persistence or auto-execution is added.
type Scheduler struct {
	config Config
}

// New validates the configuration and returns a download scheduler instance.
func New(config Config) (*Scheduler, error) {
	var err error
	func() {
		defer recoverTo(&err)
		validateConfig(config)
	}()
	if err != nil {
		return nil, err
	}
	return &Scheduler{config: config}, nil
}

// Config returns a copy of the frozen instance configuration.
func (s *Scheduler) Config() Config { return s.config }

// CreateTask builds a fresh task state from explicit facts only.
func (s *Scheduler) CreateTask(input CreateTaskInput) (state State, err error) {
	defer recoverTo(&err)
	if input.hadTaskID {
		fail("Invalid task input")
	}
	identity(input.SeedHash)
	derived, reused, ok := parseResume(input.SeedHash, input.Resume)
	state = State{Version: 1, SeedHash: input.SeedHash, Config: s.config, Intent: "ready",
		Price: Slider{Mode: "auto"}, Seats: []string{}, Content: newContentStore(),
		Completed: map[string]string{}, Sellers: map[string]*Seller{}, Pools: map[string]*Pool{}, Requests: map[string]*Request{},
		Spent: "0", SeenEvents: map[string]bool{}}
	registerSeed(&state)
	if ok {
		applyFileInfo(&state, derived, reused)
		// Providing resume asserts the local Seed is verified.
		state.Completed[state.SeedHash] = "reused"
	}
	return state, nil
}

func RestoreTask(snapshot State) (state State, err error) {
	defer recoverTo(&err)
	state, err = cloneState(snapshot)
	if err != nil {
		return State{}, err
	}
	s := &state
	if s.Version != 1 || s.SeedHash == "" {
		fail("Unsupported task snapshot")
	}
	validateConfig(s.Config)
	integer(s.Now, 0)
	integer(s.Revision, 0)
	integer(s.Sequence, 0)
	identity(s.SeedHash)
	validatePriorityBlocks(s, s.PriorityBlocks)
	if s.Intent != "ready" && s.Intent != "run" && s.Intent != "pause" && s.Intent != "cancel" {
		fail("Invalid snapshot intent")
	}
	sats(s.Spent)
	if s.QuoteDiscovery != nil && s.QuoteDiscovery.PendingCommandID != nil {
		identity(*s.QuoteDiscovery.PendingCommandID)
	}
	if s.Failure != nil {
		if s.Failure.Code != "insufficient-funds" || s.Sellers[s.Failure.SellerID] == nil {
			fail("Invalid task failure")
		}
		sats(s.Failure.Required)
	}
	if s.Price.Mode != "auto" && s.Price.Mode != "manual" {
		fail("Invalid snapshot slider")
	}
	if s.Price.ManualValue != nil {
		sats(*s.Price.ManualValue)
	}
	if s.Price.Mode == "manual" && s.Price.ManualValue == nil {
		fail("Missing manual target")
	}
	if s.Seats == nil {
		fail("Invalid snapshot seats")
	}
	for _, id := range s.Seats {
		identity(id)
		if s.Sellers[seatSeller(s, id)] == nil {
			fail("Unknown seat seller")
		}
	}
	var derivedManifest *derivedFileInfo
	if s.Manifest != nil {
		derived, derr := func() (d derivedFileInfo, err error) {
			defer recoverTo(&err)
			d = deriveFileInfo(s.SeedHash, s.Manifest.BlockHashes)
			return d, nil
		}()
		if derr != nil {
			fail("Unsupported task snapshot")
		}
		derivedManifest = &derived
	}
	for _, item := range s.Content.Values() {
		if item.ID == "" {
			fail("Content key mismatch")
		}
	}
	validateRestoredContent(s, derivedManifest)
	for id := range s.Completed {
		if _, ok := s.Content.Get(id); !ok {
			fail("Unknown completed content")
		}
	}
	for id, seller := range s.Sellers {
		identity(id)
		if seller.ID != id {
			fail("Seller key mismatch")
		}
		if seller.SeatSessions != nil {
			seller.SeatSessions = validateSeatSessions(s, *seller.SeatSessions)
		}
		if seller.Quote != nil {
			validateQuote(*seller.Quote)
			if seller.Quote.SellerID != id {
				fail("Quote seller mismatch")
			}
		}
		integer(seller.FailureCount, 0)
		integer(seller.BytesTotal, 0)
		integer(seller.TimeMsTotal, 0)
		if seller.Measured && seller.TimeMsTotal <= 0 {
			fail("Measured seller without recorded time")
		}
		if seller.LastAt != nil {
			integer(*seller.LastAt, 0)
		}
	}
	for _, p := range s.Pools {
		if p.Quote != nil {
			validateQuote(*p.Quote)
		}
		if p.OpeningFee == "" {
			if p.Quote != nil {
				p.OpeningFee = p.Quote.Fees.Opening
			} else {
				p.OpeningFee = "0"
			}
		}
		sats(p.OpeningFee)
		validateFees(p.Fees)
		if p.SeatIndex < 0 || p.SeatIndex >= seatsPerSeller(s) {
			fail("Invalid pool seat")
		}
		if s.Sellers[p.SellerID] == nil || (p.Quote != nil && p.Quote.SellerID != p.SellerID) {
			fail("Missing pool seller")
		}
		if !slices.Contains([]string{"opening", "open", "closing", "closed", "failed", "problem"}, p.Funding) {
			fail("Invalid funding state")
		}
		integer(p.BlockCapacity, 0)
		integer(p.PurchasedBlocks, 0)
		sats(p.Amount)
		sats(p.Committed)
		if sats(p.Committed).Cmp(sats(p.Amount)) > 0 {
			fail("Corrupt pool commitment")
		}
		if p.RequestID != nil && s.Requests[*p.RequestID] == nil {
			fail("Missing unresolved request")
		}
	}
	claims := map[string]bool{}
	for _, r := range s.Requests {
		var p *Pool
		if r.PoolID != nil {
			p = s.Pools[*r.PoolID]
			if p == nil {
				fail("Orphan request")
			}
		}
		if r.Quote.ID == "" {
			if p == nil || p.Quote == nil {
				fail("Missing purchase quote evidence")
			}
			r.Quote = cloneQuote(*p.Quote)
		}
		validateQuote(r.Quote)
		seen := map[string]bool{}
		for _, id := range r.ContentIDs {
			if _, ok := s.Content.Get(id); !ok {
				fail("Orphan request")
			}
			if seen[id] {
				fail("Duplicate request content")
			}
			seen[id] = true
		}
		if r.State == "planned" || r.State == "pending" || r.State == "unresolved" {
			if p != nil && (p.RequestID == nil || *p.RequestID != r.ID) {
				fail("Request ownership mismatch")
			}
			for _, id := range r.ContentIDs {
				if claims[id] {
					fail("Duplicate outstanding content")
				}
				if _, ok := s.Completed[id]; ok {
					fail("Duplicate outstanding content")
				}
				claims[id] = true
			}
		}
	}
	assertRequestPrices(s)
	return state, nil
}

func Step(previous State, event Event) (result Result, err error) {
	defer debugStep(previous, event, &result, &err)()
	defer recoverTo(&err)
	identity(event.EventID)
	if event.SeedHash != previous.SeedHash || event.EventID == "" {
		fail("Wrong task event")
	}
	integer(event.ReceivedAt, 0)
	integer(event.OccurredAt, 0)
	if event.OccurredAt > event.ReceivedAt {
		fail("Event received before occurrence")
	}
	if previous.SeenEvents[event.EventID] {
		return Result{State: previous, Commands: []Command{}, View: view(&previous), NextWakeAt: nextWakeAt(&previous)}, nil
	}
	if event.ReceivedAt < previous.Now {
		fail("Receive clock moved backwards")
	}
	state, e := cloneState(previous)
	if e != nil {
		return Result{}, e
	}
	s := &state
	s.Now = event.ReceivedAt
	s.Revision++
	s.SeenEvents[event.EventID] = true
	reviewed := ""
	if event.Type == "delivery" {
		if r := previous.Requests[event.RequestID]; r != nil && r.State != "settled" {
			reviewed = requestSeat(s, r)
		}
	}
	reduce(s, event)
	rejectedID := ""
	if event.Type == "request-rejected" {
		rejectedID = event.RequestID
	}
	commands := plan(s, reviewed, rejectedID)
	return Result{State: *s, Commands: commands, View: view(s), NextWakeAt: nextWakeAt(s)}, nil
}
func NextWakeAt(s State) *int64 { return nextWakeAt(&s) }
func ProjectView(s State) View  { return view(&s) }
func nextWakeAt(s *State) *int64 {
	times := []int64{}
	for _, seller := range s.Sellers {
		if seller.Quote != nil && seller.Quote.ExpiresAt > s.Now {
			times = append(times, seller.Quote.ExpiresAt)
		}
	}
	for _, p := range sortedPools(s) {
		if p.RequestID != nil {
			r := s.Requests[*p.RequestID]
			if r != nil && r.State == "pending" {
				times = append(times, r.LastProgressAt+s.Config.RequestTimeoutMs)
			}
		}
	}
	for _, r := range s.Requests {
		if r.PoolID == nil && r.State == "pending" {
			times = append(times, r.LastProgressAt+s.Config.RequestTimeoutMs)
		}
	}
	var at *int64
	for _, t := range times {
		if t > s.Now && (at == nil || t < *at) {
			value := t
			at = &value
		}
	}
	return at
}

func workCost(s *State, q Quote, items []Content) *big.Int {
	tail, hasTail := tailBlockID(s.Manifest)
	total := big.NewInt(0)
	for _, item := range items {
		total.Add(total, price(q, item, hasTail && item.Kind == "block" && item.ID == tail))
	}
	return total
}
func workRequired(s *State, q Quote, fees Fees, items []Content) *big.Int {
	return new(big.Int).Add(workCost(s, q, items), reserve(fees, int64(len(items))))
}

// dispatchWork 发出已分配工作；p 为 nil 表示零额无池派发（poolId 为 null，
// 不触达任何池状态），feeVersion 回退到请求冻结报价的费用版本。
func dispatchWork(s *State, p *Pool, r *Request, commands *[]Command) {
	r.State = "pending"
	r.StartedAt = s.Now
	r.LastProgressAt = s.Now
	reason := "download"
	first, _ := s.Content.Get(r.ContentIDs[0])
	if first.Kind == "seed" {
		reason = "seed-first"
	}
	c := base(s, reason)
	c.Type = "download"
	if p != nil {
		c.PoolID = &p.ID
	}
	c.RequestID = r.ID
	c.ContentIDs = append([]string{}, r.ContentIDs...)
	q := cloneQuote(r.Quote)
	c.Quote = &q
	c.Prices = map[string]Sats{}
	total := big.NewInt(0)
	for id, v := range r.Prices {
		c.Prices[id] = v
		total.Add(total, sats(v))
	}
	c.MaxPayment = total.String()
	seatIndex := valueOrZero(r.SeatIndex)
	if p != nil {
		seatIndex = p.SeatIndex
	}
	c.SeatIndex = &seatIndex
	c.PriceLimit = effectivePrice(s).String()
	feeVersion := r.Quote.Fees.Version
	if p != nil {
		feeVersion = p.Fees.Version
	}
	c.FeeVersion = &feeVersion
	r.CommandID = c.CommandID
	if p != nil {
		p.RequestID = &r.ID
		p.Scheduling = "serving"
	}
	*commands = append(*commands, c)
}

// plan assigns exclusive work before preparing funding. Completion of one
// request reviews only that seller; no global round or pool-lifetime block cap.
func plan(s *State, reviewed, rejectedID string) []Command {
	failedSeats := map[string]bool{}
	commands := []Command{}
	for _, r := range sortedRequests(s) {
		if r.ID == rejectedID && r.State == "rejected" {
			failedSeats[requestSeat(s, r)] = true
		}
		if r.State != "pending" || s.Now < r.LastProgressAt+s.Config.RequestTimeoutMs {
			continue
		}
		r.State = "unresolved"
		if r.PoolID == nil {
			r.State = "rejected"
			failedSeats[requestSeat(s, r)] = true
			recordFailedAttempt(s.Sellers[r.Quote.SellerID], r.TransferredBytes, r.StartedAt, s.Now)
			continue
		}
		p := s.Pools[*r.PoolID]
		recordFailedAttempt(s.Sellers[p.SellerID], r.TransferredBytes, r.StartedAt, s.Now)
		drain(s, p, &commands, "request-timeout")
		p.Funding = "problem"
		p.Scheduling = "retired"
	}
	_, quotes, _ := recommendations(s)
	if s.QuoteDiscovery != nil && len(validQuotes(s)) > 0 {
		s.QuoteDiscovery.Armed = true
		s.QuoteDiscovery.Failed = false
	}
	complete := s.Manifest != nil && len(pendingContent(s)) == 0
	enabled := s.Intent == "run" && s.Failure == nil && !complete
	awaiting := s.Manifest == nil && len(pendingContent(s)) == 0
	seedPoolID := ""
	for _, p := range sortedPools(s) {
		if p.SeedPurchased {
			seedPoolID = p.ID
			break
		}
	}
	if seedPoolID == "" && s.Completed[s.SeedHash] == "purchased" {
		var latest *Request
		for _, r := range sortedRequests(s) {
			if r.State == "settled" && slices.Contains(r.ContentIDs, s.SeedHash) &&
				(latest == nil || r.StartedAt > latest.StartedAt || (r.StartedAt == latest.StartedAt && compareStrings(r.ID, latest.ID) > 0)) {
				latest = r
			}
		}
		if latest != nil && latest.PoolID != nil {
			seedPoolID = *latest.PoolID
		}
	}
	awaitingSeedClose := seedPoolID != "" && s.Pools[seedPoolID].Funding != "closed"
	type seat struct {
		quote     Quote
		index     int64
		sessionID string
	}
	seats := map[string]seat{}
	ids := []string{}
	if enabled {
		for _, q := range quotes {
			for index := int64(0); index < seatsPerSeller(s); index++ {
				sessionID := q.SessionID
				if sessions := s.Sellers[q.SellerID].SeatSessions; sessions != nil {
					sessionID = (*sessions)[strconv.FormatInt(index, 10)]
					if sessionID == "" {
						continue
					}
				}
				id := seatKey(s, q.SellerID, index)
				if failedSeats[id] {
					continue
				}
				seats[id] = seat{q, index, sessionID}
				ids = append(ids, id)
			}
		}
	}
	desired := newOrderedSet()
	for _, id := range s.Seats {
		if _, ok := seats[id]; awaiting || ok {
			desired.add(id)
		}
	}
	trimmed := map[string]bool{}
	order := desired.list()
	sort.SliceStable(order, func(i, j int) bool { return bestSeatFirst(s)(order[i], order[j]) < 0 })
	kept, unmeasured := int64(0), int64(0)
	for _, id := range order {
		measured := seatMeasured(s, id)
		if kept >= seatCap(s) || (!measured && unmeasured >= unmeasuredCap(s)) {
			desired.delete(id)
			trimmed[id] = true
		} else {
			kept++
			if !measured {
				unmeasured++
			}
		}
	}
	if enabled && reviewed != "" {
		reviewSeats(s, []string{reviewed}, desired, ids)
	}
	if enabled && !awaiting {
		measured := []string{}
		for _, id := range ids {
			if !desired.has(id) && !trimmed[id] && seatMeasured(s, id) {
				measured = append(measured, id)
			}
		}
		sort.SliceStable(measured, func(i, j int) bool { return speedBefore(s, measured[i], measured[j]) })
		for _, id := range measured {
			if int64(desired.len()) >= seatCap(s) {
				break
			}
			desired.add(id)
		}
		newcomers := []string{}
		for _, id := range ids {
			if !desired.has(id) && !trimmed[id] && !seatMeasured(s, id) {
				newcomers = append(newcomers, id)
			}
		}
		unmeasured = 0
		for _, id := range desired.list() {
			if !seatMeasured(s, id) {
				unmeasured++
			}
		}
		for int64(desired.len()) < seatCap(s) && unmeasured < unmeasuredCap(s) && len(newcomers) > 0 {
			id := pickRandom(s, newcomers)
			newcomers = removeID(newcomers, id)
			desired.add(id)
			unmeasured++
		}
	}
	s.Seats = desired.list()
	for _, p := range sortedPools(s) {
		if !isLive(p) {
			continue
		}
		exit := ""
		if p.ID == seedPoolID {
			exit = "seed-complete"
		} else if !enabled {
			if s.Failure != nil {
				exit = s.Failure.Code
			} else if complete {
				exit = "content-complete"
			} else {
				exit = s.Intent
			}
		} else if !awaiting && !desired.has(poolSeat(s, p)) {
			exit = "strategy-change"
		}
		if exit == "" || (s.Intent == "ready" && s.Failure == nil && !complete) {
			continue
		}
		if p.RequestID != nil {
			r := s.Requests[*p.RequestID]
			if r != nil && r.State == "planned" && (s.Failure == nil || s.Intent != "run" || complete) {
				r.State = "rejected"
				p.RequestID = nil
			}
		}
		drain(s, p, &commands, exit)
	}
	// 无池计划工作（部分交付续批）继续派发：席位仍被期望且报价未过期时直接发出；
	// 退出/终态条件下取消尚未形成购买授权的计划工作（pending/unresolved 责任保留）。
	if !awaitingSeedClose {
		for _, r := range sortedRequests(s) {
			if r.State != "planned" || r.PoolID != nil {
				continue
			}
			seatID := seatKey(s, r.Quote.SellerID, valueOrZero(r.SeatIndex))
			if !enabled {
				if s.Failure == nil || s.Intent != "run" || complete {
					r.State = "rejected"
				}
				continue
			}
			if s.Failure != nil || r.Quote.ExpiresAt <= s.Now || (!awaiting && !desired.has(seatID)) {
				r.State = "rejected"
				continue
			}
			dispatchWork(s, nil, r, &commands)
		}
	}
	// 已持久化的分配继续；新分配与既有工作的执行分开。
	if s.Intent == "run" && !complete {
		for _, p := range sortedPools(s) {
			if p.Funding != "open" || p.RequestID == nil {
				continue
			}
			r := s.Requests[*p.RequestID]
			if r.State != "planned" {
				continue
			}
			items := []Content{}
			for _, cid := range r.ContentIDs {
				item, _ := s.Content.Get(cid)
				items = append(items, item)
			}
			if sats(r.Quote.BlockPrice).Cmp(effectivePrice(s)) > 0 || r.Quote.ExpiresAt <= s.Now || workRequired(s, r.Quote, p.Fees, items).Cmp(new(big.Int).Sub(sats(p.Amount), sats(p.Committed))) > 0 {
				r.State = "rejected"
				p.RequestID = nil
				drain(s, p, &commands, "work-invalidated")
			} else {
				dispatchWork(s, p, r, &commands)
			}
		}
	}
	claimed := map[string]bool{}
	for _, r := range sortedRequests(s) {
		if r.State == "planned" || r.State == "pending" || r.State == "unresolved" {
			for _, id := range r.ContentIDs {
				claimed[id] = true
			}
		}
	}
	priority := make(map[string]int, len(s.PriorityBlocks))
	for index, id := range s.PriorityBlocks {
		priority[id] = index
	}
	rank := func(id string) int {
		if index, ok := priority[id]; ok {
			return index
		}
		return len(priority)
	}
	measuredOrder := []string{}
	remaining := []string{}
	for _, id := range desired.list() {
		if seatMeasured(s, id) {
			measuredOrder = append(measuredOrder, id)
		} else {
			remaining = append(remaining, id)
		}
	}
	sort.SliceStable(measuredOrder, func(i, j int) bool { return speedBefore(s, measuredOrder[i], measuredOrder[j]) })
	randomOrder := []string{}
	for len(remaining) > 0 {
		id := pickRandom(s, remaining)
		remaining = removeID(remaining, id)
		randomOrder = append(randomOrder, id)
	}
	if enabled && !awaiting && !awaitingSeedClose {
		for _, id := range append(measuredOrder, randomOrder...) {
			if s.Failure != nil {
				break
			}
			var p *Pool
			for _, candidate := range sortedPools(s) {
				if poolSeat(s, candidate) == id && isLive(candidate) && candidate.Scheduling != "draining" && candidate.Scheduling != "retired" {
					p = candidate
					break
				}
			}
			var old *Request
			if p != nil && p.RequestID != nil {
				old = s.Requests[*p.RequestID]
			}
			if old != nil {
				continue
			}
			if hasInFlight(s, id) {
				continue
			}
			selected, ok := seats[id]
			if !ok {
				continue
			}
			q := &selected.quote
			items := []Content{}
			for _, item := range availableContent(s, *q) {
				if !claimed[item.ID] {
					items = append(items, item)
				}
			}
			if len(priority) > 0 {
				sort.SliceStable(items, func(i, j int) bool { return rank(items[i].ID) < rank(items[j].ID) })
			}
			if len(items) == 0 {
				continue
			}
			limit := s.Config.PoolBlocks
			if items[0].Kind == "seed" {
				limit = 1
			}
			if int64(len(items)) > limit {
				items = items[:limit]
			}
			// 池计划可跨多个 Kind 5。付款责任变化时由下一次分配处理剩余内容。
			firstZero := workCost(s, *q, items[:min(q.MaxBlocks, int64(len(items)))]).Sign() == 0
			for i := q.MaxBlocks; i < int64(len(items)); i += q.MaxBlocks {
				batch := items[i:min(i+q.MaxBlocks, int64(len(items)))]
				if (workCost(s, *q, batch).Sign() == 0) != firstZero {
					items = items[:i]
					break
				}
			}
			// 本批金额为零时直接派发：不要求池已开、不推进任何池状态。
			if workCost(s, *q, items).Sign() == 0 {
				tail, hasTail := tailBlockID(s.Manifest)
				prices := map[string]Sats{}
				contentIDs := []string{}
				for _, item := range items {
					prices[item.ID] = price(*q, item, hasTail && item.Kind == "block" && item.ID == tail).String()
					contentIDs = append(contentIDs, item.ID)
					claimed[item.ID] = true
				}
				requestID := nextID(s, "request")
				seatIndex := selected.index
				r := &Request{ID: requestID, Quote: cloneQuote(*q), SessionID: selected.sessionID, SeatIndex: &seatIndex, ContentIDs: contentIDs, Prices: prices, StartedAt: s.Now, LastProgressAt: s.Now, State: "planned"}
				s.Requests[requestID] = r
				dispatchWork(s, nil, r, &commands)
				continue
			}
			if p != nil && p.Funding != "open" {
				continue
			}
			if p != nil {
				affordable := append([]Content{}, items...)
				for len(affordable) > 0 && workRequired(s, *q, p.Fees, affordable).Cmp(new(big.Int).Sub(sats(p.Amount), sats(p.Committed))) > 0 {
					affordable = affordable[:len(affordable)-1]
				}
				if len(affordable) > 0 {
					items = affordable
				} else {
					drain(s, p, &commands, "pool-exhausted")
					if s.Config.SeatsPerSeller > 0 {
						continue
					}
					p = nil
				}
			}
			if p == nil && s.Config.SeatsPerSeller > 0 {
				occupied := false
				for _, pool := range sortedPools(s) {
					if poolSeat(s, pool) == id && isLive(pool) {
						occupied = true
						break
					}
				}
				if occupied {
					continue
				}
			}
			requestID := nextID(s, "request")
			poolID := ""
			if p != nil {
				poolID = p.ID
			} else {
				poolID = nextID(s, "pool")
			}
			tail, hasTail := tailBlockID(s.Manifest)
			prices := map[string]Sats{}
			contentIDs := []string{}
			count := int64(0)
			for _, item := range items {
				prices[item.ID] = price(*q, item, hasTail && item.Kind == "block" && item.ID == tail).String()
				contentIDs = append(contentIDs, item.ID)
				claimed[item.ID] = true
				if item.Kind == "block" {
					count++
				}
			}
			poolIDPtr := poolID
			r := &Request{ID: requestID, CommandID: "", PoolID: &poolIDPtr, Quote: cloneQuote(*q), ContentIDs: contentIDs, Prices: prices, StartedAt: s.Now, LastProgressAt: s.Now, State: "planned"}
			s.Requests[requestID] = r
			if p != nil {
				dispatchWork(s, p, r, &commands)
				continue
			}
			budget := workCost(s, *q, items)
			reserved := reserve(q.Fees, int64(len(items)))
			c := base(s, "work-assigned")
			c.Type = "open"
			c.PoolID = &poolID
			c.SellerID = q.SellerID
			c.SessionID = selected.sessionID
			qc := cloneQuote(*q)
			c.Quote = &qc
			c.Amount = new(big.Int).Add(budget, reserved).String()
			c.ContentBudget = budget.String()
			c.Reserve = reserved.String()
			c.OpeningFee = q.Fees.Opening
			c.BlockCapacity = &count
			c.RequestID = requestID
			c.ContentIDs = append([]string{}, contentIDs...)
			r.CommandID = c.CommandID
			s.Pools[poolID] = &Pool{ID: poolID, SellerID: q.SellerID, SeatIndex: selected.index, SessionID: selected.sessionID, Quote: &qc, OpeningFee: q.Fees.Opening, Fees: q.Fees, Amount: c.Amount, Committed: "0", BlockCapacity: count,
				Funding: "opening", Scheduling: "idle", OpenCommandID: c.CommandID, RequestID: &r.ID}
			commands = append(commands, c)
		}
	}
	if d := s.QuoteDiscovery; s.Intent == "run" && s.Failure == nil && !complete && !awaiting && !awaitingSeedClose && d != nil && d.Enabled && d.PendingCommandID == nil && (!d.Requested || d.Armed) && len(validQuotes(s)) == 0 {
		for _, item := range pendingContent(s) {
			if claimed[item.ID] {
				continue
			}
			c := base(s, "quotes-unavailable")
			c.Type = "discover"
			d.PendingCommandID = &c.CommandID
			d.Requested = true
			d.Armed = false
			commands = append(commands, c)
			break
		}
	}
	if s.Failure != nil {
		for _, p := range sortedPools(s) {
			if isLive(p) {
				drain(s, p, &commands, s.Failure.Code)
			}
		}
	}
	for _, p := range sortedPools(s) {
		if p.Funding != "open" || p.RequestID != nil || p.Scheduling != "draining" {
			continue
		}
		reason := "drain-complete"
		if p.DrainReason != nil {
			reason = *p.DrainReason
		}
		c := base(s, reason)
		c.Type = "close"
		c.PoolID = &p.ID
		c.Committed = p.Committed
		p.Funding = "closing"
		p.CloseCommandID = &c.CommandID
		commands = append(commands, c)
	}
	return commands
}

func validateConfig(c Config) {
	if c.SeatsPerSeller < 0 || c.SeatsPerSeller > 16 {
		fail("Invalid seats per seller")
	}
	sats(c.MaxBlockPrice)
	integer(c.BaseSeats, 1)
	integer(c.FloatingSeats, 1)
	integer(c.PoolBlocks, 1)
	integer(c.RequestTimeoutMs, 1)
}
func isLive(p *Pool) bool {
	return p.Funding != "closed" && p.Funding != "failed" && p.Funding != "problem"
}
func nextID(s *State, kind string) string {
	s.Sequence++
	return fmt.Sprintf("%s/%s/%d", s.SeedHash, kind, s.Sequence)
}
func base(s *State, reason string) Command {
	return Command{CommandID: nextID(s, "command"), SeedHash: s.SeedHash, Revision: s.Revision, Reason: reason}
}
func drain(s *State, p *Pool, commands *[]Command, reason string) {
	if p.Scheduling == "draining" || p.Scheduling == "retired" {
		return
	}
	p.Scheduling = "draining"
	p.DrainReason = &reason
	c := base(s, reason)
	c.Type = "drain"
	c.PoolID = &p.ID
	*commands = append(*commands, c)
}
func validateSeatSessions(s *State, sessions map[string]string) *map[string]string {
	for key, sessionID := range sessions {
		index, err := strconv.ParseInt(key, 10, 64)
		if err != nil || strconv.FormatInt(index, 10) != key || index < 0 || index >= seatsPerSeller(s) {
			fail("Invalid seller seats")
		}
		identity(sessionID)
	}
	return &sessions
}
func seatsPerSeller(s *State) int64 { return max(1, s.Config.SeatsPerSeller) }
func seatKey(s *State, sellerID string, index int64) string {
	if seatsPerSeller(s) == 1 {
		return sellerID
	}
	return fmt.Sprintf("%d:%s", index, sellerID)
}
func seatSeller(s *State, id string) string {
	if seatsPerSeller(s) == 1 {
		return id
	}
	return id[strings.IndexByte(id, ':')+1:]
}
func poolSeat(s *State, p *Pool) string      { return seatKey(s, p.SellerID, p.SeatIndex) }
func seatMeasured(s *State, id string) bool  { return hasArchive(s, seatSeller(s, id)) }
func seatSpeed(s *State, id string) *float64 { return sellerSpeed(s, seatSeller(s, id)) }

func requestSeat(s *State, r *Request) string {
	if r.PoolID != nil {
		return poolSeat(s, s.Pools[*r.PoolID])
	}
	return seatKey(s, r.Quote.SellerID, valueOrZero(r.SeatIndex))
}

func hasInFlight(s *State, id string) bool {
	for _, p := range sortedPools(s) {
		if poolSeat(s, p) == id && p.RequestID != nil {
			r := s.Requests[*p.RequestID]
			if r != nil && (r.State == "pending" || r.State == "unresolved") {
				return true
			}
		}
	}
	// 无池（零额）请求同样占用席位在途名额，按其会话+席位归属判定。
	for _, r := range s.Requests {
		if r.PoolID == nil && (r.State == "pending" || r.State == "unresolved") && seatKey(s, r.Quote.SellerID, valueOrZero(r.SeatIndex)) == id {
			return true
		}
	}
	return false
}

func valueOrZero(v *int64) int64 {
	if v == nil {
		return 0
	}
	return *v
}
func speedBefore(s *State, a, b string) bool {
	av, bv := 0.0, 0.0
	if v := seatSpeed(s, a); v != nil {
		av = *v
	}
	if v := seatSpeed(s, b); v != nil {
		bv = *v
	}
	if av != bv {
		return av > bv
	}
	return compareStrings(a, b) < 0
}
func bestSeatFirst(s *State) func(a, b string) int {
	return func(a, b string) int {
		if hasInFlight(s, a) != hasInFlight(s, b) {
			if hasInFlight(s, a) {
				return -1
			}
			return 1
		}
		if seatMeasured(s, a) != seatMeasured(s, b) {
			if seatMeasured(s, a) {
				return -1
			}
			return 1
		}
		if speedBefore(s, a, b) {
			return -1
		}
		if speedBefore(s, b, a) {
			return 1
		}
		return 0
	}
}
func reviewSeats(s *State, reviewed []string, desired *orderedSet, qualified []string) {
	for _, id := range reviewed {
		if !desired.has(id) || !seatMeasured(s, id) || hasInFlight(s, id) {
			continue
		}
		ranked := []string{}
		for _, sid := range desired.list() {
			if seatMeasured(s, sid) {
				ranked = append(ranked, sid)
			}
		}
		sort.SliceStable(ranked, func(i, j int) bool { return speedBefore(s, ranked[i], ranked[j]) })
		rank := slices.Index(ranked, id) + 1
		if int64(rank) <= s.Config.BaseSeats {
			continue
		}
		measured := []string{}
		newcomers := []string{}
		for _, sid := range qualified {
			if desired.has(sid) {
				continue
			}
			if seatMeasured(s, sid) {
				measured = append(measured, sid)
			} else {
				newcomers = append(newcomers, sid)
			}
		}
		sort.SliceStable(measured, func(i, j int) bool { return speedBefore(s, measured[i], measured[j]) })
		if len(measured) > 0 && *seatSpeed(s, measured[0]) > *seatSpeed(s, id) {
			desired.delete(id)
			desired.add(measured[0])
			continue
		}
		unmeasured := int64(0)
		for _, sid := range desired.list() {
			if !seatMeasured(s, sid) {
				unmeasured++
			}
		}
		if len(newcomers) > 0 && unmeasured < s.Config.FloatingSeats {
			desired.delete(id)
			desired.add(pickRandom(s, newcomers))
		}
	}
}
func pickRandom(s *State, ids []string) string {
	sorted := append([]string{}, ids...)
	sort.Slice(sorted, func(i, j int) bool {
		return slices.Compare(utf16.Encode([]rune(sorted[i])), utf16.Encode([]rune(sorted[j]))) < 0
	})
	seed := fmt.Sprintf("%s|%d|%s", s.SeedHash, s.Sequence, strings.Join(sorted, ","))
	hash := uint32(2166136261)
	for _, unit := range utf16.Encode([]rune(seed)) {
		hash ^= uint32(unit)
		hash *= 16777619
	}
	return sorted[int(hash%uint32(len(sorted)))]
}
func removeID(ids []string, id string) []string {
	for i, v := range ids {
		if v == id {
			return append(ids[:i], ids[i+1:]...)
		}
	}
	return ids
}
func cloneState(s State) (State, error) {
	encoded, err := json.Marshal(s)
	if err != nil {
		return State{}, err
	}
	var result State
	err = json.Unmarshal(encoded, &result)
	return result, err
}
func recoverTo(err *error) {
	if r := recover(); r != nil {
		if k, ok := r.(kernelPanic); ok {
			*err = k.err
			return
		}
		panic(r)
	}
}
func sortedPools(s *State) []*Pool {
	ids := []string{}
	for id := range s.Pools {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool {
		a, b := idSequence(ids[i]), idSequence(ids[j])
		if a != b {
			return a < b
		}
		return ids[i] < ids[j]
	})
	result := []*Pool{}
	for _, id := range ids {
		result = append(result, s.Pools[id])
	}
	return result
}
func sortedRequests(s *State) []*Request {
	ids := []string{}
	for id := range s.Requests {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool {
		a, b := idSequence(ids[i]), idSequence(ids[j])
		if a != b {
			return a < b
		}
		return ids[i] < ids[j]
	})
	result := []*Request{}
	for _, id := range ids {
		result = append(result, s.Requests[id])
	}
	return result
}
func idSequence(id string) int64 {
	i := strings.LastIndex(id, "/")
	if i < 0 {
		return 0
	}
	value, err := strconv.ParseInt(id[i+1:], 10, 64)
	if err != nil {
		return 0
	}
	return value
}
func compareStrings(a, b string) int {
	if a < b {
		return -1
	}
	if a > b {
		return 1
	}
	return 0
}

type orderedSet struct {
	items []string
	set   map[string]bool
}

func newOrderedSet() *orderedSet { return &orderedSet{set: map[string]bool{}} }
func (o *orderedSet) add(id string) {
	if !o.set[id] {
		o.set[id] = true
		o.items = append(o.items, id)
	}
}
func (o *orderedSet) delete(id string) {
	if o.set[id] {
		delete(o.set, id)
		o.items = removeID(o.items, id)
	}
}
func (o *orderedSet) has(id string) bool { return o.set[id] }
func (o *orderedSet) len() int           { return len(o.items) }
func (o *orderedSet) list() []string     { return append([]string{}, o.items...) }
