package scheduler

import (
	"math/big"
	"slices"
)

func ensureSeller(s *State, id string, online bool) *Seller {
	if s.Sellers[id] == nil {
		s.Sellers[id] = &Seller{ID: id, Online: online}
	}
	return s.Sellers[id]
}

// recordFailedAttempt accumulates already-transferred bytes and elapsed time.
// A zero-byte attempt stays at zero speed but is measured.
func recordFailedAttempt(seller *Seller, bytes, startedAt, at int64) {
	seller.BytesTotal += bytes
	elapsed := at - startedAt
	if elapsed < 1 {
		elapsed = 1
	}
	seller.TimeMsTotal += elapsed
	seller.Measured = true
	seller.LastAt = &at
}

// registerSeed records the seed content; exactly one per task.
func registerSeed(s *State) {
	s.Content.Set(Content{ID: s.SeedHash, Kind: "seed"})
}

// markReused appends reused blocks; it never overwrites a purchase record and
// never releases an outstanding claim. Already-purchased blocks keep purchased.
func markReused(s *State, reused []string, blocks map[string]bool) {
	seen := map[string]bool{}
	unique := []string{}
	for _, id := range reused {
		if seen[id] {
			continue
		}
		seen[id] = true
		unique = append(unique, id)
	}
	for _, id := range unique {
		if !blocks[id] {
			fail("Unknown reused content")
		}
	}
	for _, id := range unique {
		for _, request := range s.Requests {
			if (request.State == "planned" || request.State == "pending" || request.State == "unresolved") && containsString(request.ContentIDs, id) {
				fail("Reusing unresolved content")
			}
		}
	}
	for _, id := range unique {
		if s.Completed[id] == "purchased" {
			continue
		}
		if _, ok := s.Completed[id]; !ok {
			s.Completed[id] = "reused"
		}
	}
}

// applyFileInfo registers the derived unique blocks, marks reused blocks and
// records the manifest.
func applyFileInfo(s *State, derived derivedFileInfo, reused []string) {
	for _, id := range derived.order {
		if old, ok := s.Content.Get(id); ok {
			if old.Kind != "block" {
				fail("Conflicting content identity")
			}
			continue
		}
		s.Content.Set(Content{ID: id, Kind: "block"})
	}
	markReused(s, reused, derived.blocks)
	manifest := cloneManifest(&derived.manifest)
	s.Manifest = manifest
}

func containsString(values []string, target string) bool {
	for _, value := range values {
		if value == target {
			return true
		}
	}
	return false
}

func boolValue(value *bool) bool { return value != nil && *value }

func intValue(value *int64, fallback int64) int64 {
	if value == nil {
		return fallback
	}
	return *value
}

func validatePriorityBlocks(s *State, ids []string) {
	seen := make(map[string]bool, len(ids))
	for _, id := range ids {
		item, ok := s.Content.Get(id)
		if !ok || item.Kind != "block" || seen[id] {
			fail("Invalid priority blocks")
		}
		seen[id] = true
	}
}

func reduce(s *State, event Event) {
	switch event.Type {
	case "start", "resume":
		if s.Intent != "cancel" {
			s.Intent = "run"
			if event.Type == "resume" && s.QuoteDiscovery != nil && s.QuoteDiscovery.PendingCommandID == nil {
				s.QuoteDiscovery.Requested = false
				s.QuoteDiscovery.Failed = false
			}
		}
	case "quote-source":
		if event.Enabled == nil {
			fail("Missing quote source capability")
		}
		if s.QuoteDiscovery == nil {
			s.QuoteDiscovery = &QuoteDiscovery{}
		}
		s.QuoteDiscovery.Enabled = *event.Enabled
	case "quotes-requested", "quotes-request-failed":
		if d := s.QuoteDiscovery; d != nil && d.PendingCommandID != nil && *d.PendingCommandID == event.CommandID {
			d.PendingCommandID = nil
			d.Failed = event.Type == "quotes-request-failed"
			if d.Failed {
				d.Armed = false
			}
		}
	case "pause":
		if s.Intent != "cancel" {
			s.Intent = "pause"
		}
	case "cancel":
		s.Intent = "cancel"
	case "tick":
	case "prioritize-blocks":
		if event.BlockHashes == nil {
			fail("Invalid priority blocks")
		}
		validatePriorityBlocks(s, event.BlockHashes)
		s.PriorityBlocks = append([]string(nil), event.BlockHashes...)
		// Wake-up only.
	case "limits":
		if event.MaxBlockPrice != nil {
			sats(*event.MaxBlockPrice)
			s.Config.MaxBlockPrice = *event.MaxBlockPrice
		}
		if event.BaseSeats != nil {
			integer(*event.BaseSeats, 1)
			s.Config.BaseSeats = *event.BaseSeats
		}
		if event.FloatingSeats != nil {
			integer(*event.FloatingSeats, 1)
			s.Config.FloatingSeats = *event.FloatingSeats
		}
	case "slider":
		sats(event.Value)
		if event.Slider != "price" {
			fail("Invalid slider")
		}
		value := event.Value
		s.Price = Slider{Mode: "manual", ManualValue: &value}
	case "automatic":
		if event.Slider != "price" {
			fail("Invalid slider")
		}
		s.Price.Mode = "auto"
	case "manifest":
		if event.BlockHashes == nil {
			fail("Invalid manifest")
		}
		if event.reusedWasNull {
			fail("Invalid manifest")
		}
		derived, reused := parseManifestPayload(s.SeedHash, event.BlockHashes, event.ReusedBlockHashes)
		if s.Manifest != nil {
			// The manifest (including order and duplicates) is immutable once
			// known; identical re-deliveries may only append valid reused blocks.
			if !sameManifest(s.Manifest, &derived.manifest) {
				fail("Conflicting manifest")
			}
			markReused(s, reused, derived.blocks)
			break
		}
		applyFileInfo(s, derived, reused)
	case "quote":
		if event.Quote == nil {
			fail("invalid quote")
		}
		validateQuote(*event.Quote)
		quote := cloneQuote(*event.Quote)
		seller := ensureSeller(s, quote.SellerID, true)
		if seller.Quote == nil || quote.Version > seller.Quote.Version {
			seller.Quote = &quote
		}
	case "seller":
		identity(event.SellerID)
		seller := ensureSeller(s, event.SellerID, false)
		seller.Online = boolValue(event.Online)
		if event.SeatSessions != nil {
			seller.SeatSessions = validateSeatSessions(s, *event.SeatSessions)
		}
	case "fees":
		if event.Fees == nil {
			fail("invalid fee contract")
		}
		validateFees(*event.Fees)
		pool := s.Pools[event.PoolID]
		if pool == nil {
			fail("Unknown fee contract")
		}
		if event.Fees.Version > pool.Fees.Version {
			pool.Fees = *event.Fees
		}
	case "pool-available":
		identity(event.PoolID)
		identity(event.SellerID)
		identity(event.SessionID)
		sats(event.Amount)
		sats(event.Committed)
		if event.Fees == nil {
			fail("invalid fee contract")
		}
		validateFees(*event.Fees)
		if sats(event.Committed).Cmp(sats(event.Amount)) > 0 {
			fail("Corrupt pool commitment")
		}
		if old := s.Pools[event.PoolID]; old != nil {
			if old.SellerID != event.SellerID || old.SessionID != event.SessionID || old.Amount != event.Amount || old.Committed != event.Committed {
				fail("Conflicting pool observation")
			}
			break
		}
		ensureSeller(s, event.SellerID, true)
		s.Pools[event.PoolID] = &Pool{ID: event.PoolID, SellerID: event.SellerID, SessionID: event.SessionID,
			OpeningFee: "0", Fees: *event.Fees, Amount: event.Amount, Committed: event.Committed, Funding: "open", Scheduling: "idle",
			OpeningObserved: true}
	case "opening-sent":
		pool := s.Pools[event.PoolID]
		if pool == nil || pool.OpenCommandID != event.CommandID {
			fail("Uncorrelated opening")
		}
	case "opened":
		pool := s.Pools[event.PoolID]
		if pool == nil || pool.OpenCommandID != event.CommandID {
			fail("Uncorrelated opening")
		}
		if pool.OpeningObserved {
			break
		}
		if pool.Funding != "opening" && pool.Funding != "problem" {
			break
		}
		if event.ActualOpeningFee != nil {
			pool.OpeningFee = *event.ActualOpeningFee
		}
		s.Spent = addSats(s.Spent, pool.OpeningFee)
		pool.OpeningObserved = true
		if pool.Funding == "opening" {
			pool.Funding = "open"
		}
	case "open-failed":
		pool := s.Pools[event.PoolID]
		if pool == nil || pool.OpenCommandID != event.CommandID {
			fail("Uncorrelated failure")
		}
		if pool.OpeningObserved || (pool.Funding != "opening" && pool.Funding != "problem") {
			break
		}
		if boolValue(event.Released) {
			pool.Funding = "failed"
		} else {
			pool.Funding = "problem"
		}
		if event.InsufficientFunds && s.Failure == nil {
			s.Failure = &TaskFailure{Code: "insufficient-funds", SellerID: pool.SellerID, Required: addSats(pool.Amount, pool.OpeningFee)}
		}
		if pool.RequestID != nil {
			work := s.Requests[*pool.RequestID]
			if work != nil && work.State == "planned" {
				work.State = "rejected"
				pool.RequestID = nil
			}
		}
		pool.Scheduling = "retired"
	case "unknown":
		pool := s.Pools[event.PoolID]
		if pool == nil {
			fail("Unknown pool result")
		}
		var request *Request
		for _, candidate := range s.Requests {
			if candidate.PoolID != nil && *candidate.PoolID == pool.ID && candidate.CommandID == event.CommandID {
				request = candidate
				break
			}
		}
		if request != nil && (request.State == "settled" || request.State == "rejected") && event.CommandID != pool.OpenCommandID {
			break
		}
		if event.CommandID == pool.OpenCommandID && pool.OpeningObserved {
			break
		}
		correlated := event.CommandID == pool.OpenCommandID ||
			(pool.CloseCommandID != nil && event.CommandID == *pool.CloseCommandID) ||
			(request != nil && event.CommandID == request.CommandID)
		if !correlated {
			fail("Uncorrelated unknown result")
		}
		if pool.Funding == "closed" || pool.Funding == "failed" || pool.Funding == "problem" {
			break
		}
		if request != nil && request.State == "planned" {
			request.State = "rejected"
			pool.RequestID = nil
		} else if request != nil {
			request.State = "unresolved"
		}
		pool.Funding = "problem"
		pool.Scheduling = "retired"
	case "progress":
		identity(event.RequestID)
		request := s.Requests[event.RequestID]
		if request == nil || request.State != "pending" {
			break
		}
		if event.Bytes == nil {
			fail("Invalid integer quantity")
		}
		integer(*event.Bytes, 0)
		if *event.Bytes > request.TransferredBytes {
			request.TransferredBytes = *event.Bytes
			request.LastProgressAt = s.Now
		}
	case "delivery":
		identity(event.RequestID)
		request := s.Requests[event.RequestID]
		if request == nil {
			fail("Unknown delivery request")
		}
		if request.State == "settled" {
			break
		}
		if request.State != "pending" && request.State != "unresolved" {
			fail("Delivery without outstanding purchase authorization")
		}
		var pool *Pool
		if request.PoolID != nil {
			pool = s.Pools[*request.PoolID]
		}
		if pool != nil && (pool.Funding == "closed" || pool.Funding == "failed") {
			fail("Delivery after pool settlement")
		}
		integer(event.StartedAt, 0)
		integer(event.EndedAt, event.StartedAt+1)
		if event.EndedAt > s.Now {
			fail("Future delivery")
		}
		seen := make(map[string]bool, len(event.Accepted))
		for _, id := range event.Accepted {
			if seen[id] || !containsString(request.ContentIDs, id) {
				fail("Invalid accepted content")
			}
			seen[id] = true
		}
		if event.AcceptedBlockBytes == nil {
			fail("Invalid integer quantity")
		}
		integer(*event.AcceptedBlockBytes, 0)
		acceptedBlocks := 0
		for _, id := range event.Accepted {
			item, _ := s.Content.Get(id)
			if item.Kind == "block" {
				acceptedBlocks++
			}
		}
		// acceptedBlockBytes counts only verified block bytes in this accepted
		// set, excluding the seed and duplicate positions. Protocol payloads
		// are non-empty, so verified blocks imply a positive total; no blocks
		// implies zero.
		if (acceptedBlocks == 0 && *event.AcceptedBlockBytes != 0) || (acceptedBlocks > 0 && *event.AcceptedBlockBytes <= 0) {
			fail("Invalid accepted bytes")
		}
		expected := big.NewInt(0)
		for _, id := range event.Accepted {
			expected.Add(expected, sats(request.Prices[id]))
		}
		if sats(event.Paid).Cmp(expected) != 0 {
			fail("Payment differs from authorization")
		}
		if pool != nil {
			committed := sats(pool.Committed)
			committed.Add(committed, expected)
			if committed.Cmp(sats(pool.Amount)) > 0 {
				fail("Pool overspend")
			}
			pool.Committed = committed.String()
			pool.PurchasedBlocks += int64(acceptedBlocks)
		}
		s.Spent = addSats(s.Spent, expected.String())
		prefix := acceptedBlocks > 0 && len(event.Accepted) < len(request.ContentIDs) && slices.Equal(event.Accepted, request.ContentIDs[:len(event.Accepted)])
		continuing := prefix && request.State == "pending" && (pool == nil || (pool.Funding == "open" && pool.Scheduling == "serving")) && s.Intent == "run" && s.Failure == nil
		request.State = "settled"
		if pool != nil {
			pool.RequestID = nil
		}
		if continuing {
			ids := append([]string{}, request.ContentIDs[len(event.Accepted):]...)
			prices := map[string]Sats{}
			for _, id := range ids {
				prices[id] = request.Prices[id]
			}
			id := nextID(s, "request")
			next := &Request{ID: id, Quote: cloneQuote(request.Quote), ContentIDs: ids, Prices: prices, StartedAt: s.Now, LastProgressAt: s.Now, State: "planned"}
			if pool != nil {
				poolID := pool.ID
				next.PoolID = &poolID
				pool.RequestID = &id
			} else {
				next.SessionID = request.SessionID
				next.SeatIndex = request.SeatIndex
			}
			s.Requests[id] = next
		}
		for _, id := range event.Accepted {
			s.Completed[id] = "purchased"
			if pool != nil && id == s.SeedHash {
				pool.SeedPurchased = true
			}
		}
		sellerID := request.Quote.SellerID
		if pool != nil {
			sellerID = pool.SellerID
		}
		seller := s.Sellers[sellerID]
		if len(event.Accepted) == 0 {
			seller.Blacklisted = true
			seller.FailureCount++
			recordFailedAttempt(seller, 0, event.StartedAt, event.EndedAt)
		} else if acceptedBlocks > 0 {
			seller.BytesTotal += *event.AcceptedBlockBytes
			seller.TimeMsTotal += event.EndedAt - event.StartedAt
			seller.Measured = true
			seller.LastAt = &event.EndedAt
		}
		if pool != nil && pool.Funding == "open" && pool.Scheduling != "draining" && pool.Scheduling != "retired" {
			pool.Scheduling = "serving"
		}
	case "request-rejected":
		request := s.Requests[event.RequestID]
		if request == nil || (request.State != "pending" && request.State != "unresolved") {
			break
		}
		var pool *Pool
		if request.PoolID != nil {
			pool = s.Pools[*request.PoolID]
		}
		if request.PoolID != nil && !boolValue(event.SafeToRetry) {
			request.State = "unresolved"
			if pool != nil {
				pool.Funding = "problem"
				pool.Scheduling = "retired"
			}
		} else {
			request.State = "rejected"
			if pool != nil {
				pool.RequestID = nil
				if pool.Scheduling != "retired" {
					pool.Scheduling = "draining"
					reason := "request-rejected"
					pool.DrainReason = &reason
				}
			}
		}
	case "closed":
		pool := s.Pools[event.PoolID]
		if pool == nil || pool.CloseCommandID == nil || *pool.CloseCommandID != event.CommandID || pool.RequestID != nil {
			fail("Uncorrelated or unsafe close")
		}
		if pool.Funding == "closed" {
			break
		}
		total := new(big.Int).Set(sats(event.Returned))
		total.Add(total, sats(event.Spent))
		total.Add(total, sats(pool.Committed))
		if total.Cmp(sats(pool.Amount)) != 0 {
			fail("Close money mismatch")
		}
		pool.Funding = "closed"
		pool.Scheduling = "retired"
		returned := event.Returned
		pool.Returned = &returned
		s.Spent = addSats(s.Spent, event.Spent)
	case "refund-available":
		pool := s.Pools[event.PoolID]
		if pool == nil || pool.Funding != "closed" {
			fail("Refund before close observation")
		}
		pool.RefundAvailable = true
	default:
		fail("Unknown scheduler event")
	}
}

func assertRequestPrices(s *State) {
	tail, hasTail := tailBlockID(s.Manifest)
	for _, request := range s.Requests {
		for _, id := range request.ContentIDs {
			item, _ := s.Content.Get(id)
			expected := price(request.Quote, item, hasTail && item.Kind == "block" && id == tail)
			if sats(request.Prices[id]).Cmp(expected) != 0 {
				fail("Corrupt request prices")
			}
		}
	}
}
