package brk

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"net"
	"sort"
	"sync"
	"time"
)

// StartRetryUdpContext starts a retrying UDP server and returns a closeable handle.
func StartRetryUdpContext(ctx context.Context, hostName, portNum string, config RetryConfig, processor func(incoming, outgoing chan UdpMessage)) (*RetryUdpServer, error) {
	if ctx == nil {
		return nil, fmt.Errorf("start retry UDP server failed: expected non-nil context")
	}
	if processor == nil {
		return nil, fmt.Errorf("start retry UDP server failed: expected non-nil processor")
	}

	resolved, err := ResolveRetryConfig(config)
	if err != nil {
		return nil, err
	}
	sessionID, err := newSessionID()
	if err != nil {
		return nil, err
	}

	stats := NewDeliveryStats()
	seenCache := newReceivedMessageCache()
	reassembly := newReassemblyCacheWithLimits(resolved.MaxReassemblyGroups, resolved.MaxReassemblyBytes, stats)
	ordering := newOrderingCacheWithLimits(resolved.MaxOrderingHeldPeer, resolved.MaxOrderingHeldTotal, stats)
	sequences := newPeerSequenceTracker()
	cache := map[retryCacheKey]retryCacheEntry{}
	cacheLock := sync.Mutex{}
	appincoming := make(chan UdpMessage, resolved.QueueLength)
	appoutgoing := make(chan UdpMessage, resolved.QueueLength)
	requests := make(chan outboundRequest, resolved.QueueLength)
	writeResults := make(chan WriteResult, resolved.MaxPending)
	retryCtx, retryCancel := context.WithCancel(ctx)
	retryDone := make(chan struct{})

	retryProcessor := func(netincoming, netoutgoing chan UdpMessage) {
		defer close(retryDone)
		retryTasks := sync.WaitGroup{}
		retryTasks.Add(3)
		go func() {
			defer retryTasks.Done()
			retryCachedMessages(retryCtx, resolved, cache, &cacheLock, netoutgoing, stats)
		}()
		go func() {
			defer retryTasks.Done()
			forwardRetryIncoming(retryCtx, resolved, seenCache, reassembly, ordering, cache, &cacheLock, appincoming, netincoming, netoutgoing, stats)
		}()
		go func() {
			defer retryTasks.Done()
			forwardWriteResults(retryCtx, resolved, cache, &cacheLock, writeResults, stats)
		}()
		forwardRetryOutgoing(retryCtx, resolved, sessionID, sequences, cache, &cacheLock, appoutgoing, requests, netoutgoing, stats)
		retryTasks.Wait()
		finishPendingDeliveries(cache, &cacheLock, time.Now())
	}

	network, err := startUdpContext(retryCtx, hostName, portNum, resolved.QueueLength, stats, writeResults, true, retryProcessor)
	if err != nil {
		retryCancel()
		return nil, err
	}

	go processor(appincoming, appoutgoing)
	done := make(chan struct{})
	go func() {
		<-network.Done()
		retryCancel()
		<-retryDone
		close(done)
	}()
	return &RetryUdpServer{Incoming: appincoming, Outgoing: appoutgoing, Network: network, Config: resolved, requests: requests, sessionID: sessionID, cancel: retryCancel, done: done}, nil
}

// StartRetryUdp starts a retrying UDP server with default settings and blocks until it stops.
func StartRetryUdp(hostName, portNum string, processor func(a, b chan UdpMessage)) (chan UdpMessage, chan UdpMessage) {
	server, err := StartRetryUdpContext(context.Background(), hostName, portNum, RetryConfig{}, processor)
	if err != nil {
		panic(err)
	}
	<-server.Done()
	return server.Incoming, server.Outgoing
}

func retryCachedMessages(ctx context.Context, config RetryConfig, cache map[retryCacheKey]retryCacheEntry, cacheLock *sync.Mutex, netoutgoing chan UdpMessage, stats *DeliveryStats) {
	ticker := time.NewTicker(config.RetryInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			retransmitExpiredMessages(ctx, cache, cacheLock, netoutgoing, now, config, stats)
		}
	}
}

func forwardRetryIncoming(ctx context.Context, config RetryConfig, seenCache *receivedMessageCache, reassembly *reassemblyCache, ordering *orderingCache, cache map[retryCacheKey]retryCacheEntry, cacheLock *sync.Mutex, appincoming, netincoming, netoutgoing chan UdpMessage, stats *DeliveryStats) {
	defer close(appincoming)
	var flushTicks <-chan time.Time
	if config.OrderedDelivery {
		ticker := time.NewTicker(orderingFlushInterval(config.OrderingHoldTimeout))
		defer ticker.Stop()
		flushTicks = ticker.C
	}
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-flushTicks:
			released := ordering.flush(config.OrderingHoldTimeout, config.DuplicateTTL, now)
			if len(released) > 0 {
				logOrderingReleases(len(released))
			}
			for _, message := range released {
				if !sendToApp(ctx, appincoming, message) {
					return
				}
			}
		case message, ok := <-netincoming:
			if !ok {
				return
			}
			if !validateRetryPacket(message, config, stats) {
				continue
			}
			if !handleRetryIncoming(ctx, message, seenCache, reassembly, ordering, cache, cacheLock, config, appincoming, netoutgoing, stats, time.Now()) {
				return
			}
		}
	}
}

func validateRetryPacket(message UdpMessage, config RetryConfig, stats *DeliveryStats) bool {
	if message.Version == ProtocolV1 || message.Version == ProtocolV2 {
		err := validateVersionedMessage(message)
		if err != nil {
			stats.addInvalidPacket()
			logInvalidRetryPacket(message, err)
			return false
		}
	} else if message.Version != ProtocolLegacy {
		err := fmt.Errorf("expected protocol version 0, 1, or 2, received %d", message.Version)
		stats.addInvalidPacket()
		logInvalidRetryPacket(message, err)
		return false
	}
	err := verifyMessageAuthentication(message, config.AuthenticationKey)
	if err != nil {
		stats.addAuthenticationFailure()
		logAuthenticationFailure(message, err)
		return false
	}
	return true
}

func forwardRetryOutgoing(ctx context.Context, config RetryConfig, sessionID SessionID, sequences *peerSequenceTracker, cache map[retryCacheKey]retryCacheEntry, cacheLock *sync.Mutex, appoutgoing chan UdpMessage, requests chan outboundRequest, netoutgoing chan UdpMessage, stats *DeliveryStats) {
	for {
		select {
		case <-ctx.Done():
			return
		case request := <-requests:
			if !queueOutgoingRequest(ctx, config, sessionID, sequences, request, cache, cacheLock, netoutgoing, stats) {
				return
			}
		case message, ok := <-appoutgoing:
			if !ok {
				return
			}
			if !queueOutgoingRequest(ctx, config, sessionID, sequences, outboundRequest{Message: message}, cache, cacheLock, netoutgoing, stats) {
				return
			}
		}
	}
}

func retransmitExpiredMessages(ctx context.Context, cache map[retryCacheKey]retryCacheEntry, cacheLock *sync.Mutex, netoutgoing chan UdpMessage, now time.Time, config RetryConfig, stats *DeliveryStats) int {
	keys := cachedSequences(cache, cacheLock)
	retransmitted := 0
	for _, key := range keys {
		action := prepareRetryAction(cache, cacheLock, key, now, config)
		if action.Terminal {
			recordRetryTerminal(action, now, stats)
		} else if action.Send {
			select {
			case netoutgoing <- action.Entry.Message:
				stats.addRetried()
				retransmitted = retransmitted + 1
			case <-ctx.Done():
				return retransmitted
			}
		}
	}

	if retransmitted > 0 {
		logRetransmitted(retransmitted)
	}

	return retransmitted
}

func prepareRetryAction(cache map[retryCacheKey]retryCacheEntry, cacheLock *sync.Mutex, key retryCacheKey, now time.Time, config RetryConfig) retryAction {
	cacheLock.Lock()
	defer cacheLock.Unlock()
	entry, ok := cache[key]
	if !ok {
		return retryAction{}
	}
	if !entry.Message.Deadline.IsZero() && !now.Before(entry.Message.Deadline) {
		delete(cache, key)
		return retryAction{Entry: entry, Terminal: true, Status: DeliveryExpired, Reason: DeliveryReasonDeadline}
	}
	if entry.InFlight {
		return retryAction{}
	}
	if entry.NextRetry.IsZero() {
		entry.NextRetry = entry.Message.Cached.Add(config.AckTimeout)
	}
	if now.Before(entry.NextRetry) {
		cache[key] = entry
		return retryAction{}
	}
	if config.MaxAttempts > 0 && entry.Attempts >= config.MaxAttempts+1 {
		delete(cache, key)
		status := DeliveryDropped
		reason := DeliveryReasonMaxAttempts
		if entry.LastWriteFailed {
			status = DeliveryFailed
			reason = DeliveryReasonWriteFailure
		}
		return retryAction{Entry: entry, Terminal: true, Status: status, Reason: reason}
	}
	entry.Attempts = entry.Attempts + 1
	entry.InFlight = true
	entry.Message.Cached = now
	cache[key] = entry
	return retryAction{Entry: entry, Send: true}
}

func cachedSequences(cache map[retryCacheKey]retryCacheEntry, cacheLock *sync.Mutex) []retryCacheKey {
	cacheLock.Lock()
	defer cacheLock.Unlock()
	keys := make([]retryCacheKey, 0, len(cache))
	for key := range cache {
		keys = append(keys, key)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].Sequence != keys[j].Sequence {
			return keys[i].Sequence < keys[j].Sequence
		}
		return keys[i].MessageID < keys[j].MessageID
	})
	return keys
}

func forwardWriteResults(ctx context.Context, config RetryConfig, cache map[retryCacheKey]retryCacheEntry, cacheLock *sync.Mutex, results chan WriteResult, stats *DeliveryStats) {
	for {
		select {
		case <-ctx.Done():
			return
		case result, ok := <-results:
			if !ok {
				return
			}
			handleWriteResult(config, cache, cacheLock, result, stats)
		}
	}
}

func handleWriteResult(config RetryConfig, cache map[retryCacheKey]retryCacheEntry, cacheLock *sync.Mutex, result WriteResult, stats *DeliveryStats) {
	key := retryCacheKey{Sequence: result.Sequence, MessageID: result.MessageID}
	cacheLock.Lock()
	entry, exists := cache[key]
	if !exists || entry.Message.SessionID != result.SessionID || entry.Message.MessageID != result.MessageID {
		cacheLock.Unlock()
		return
	}
	entry.InFlight = false
	entry.LastWriteFailed = result.Error != ""
	if result.Error != "" {
		entry.LastError = result.Error
	}
	now := result.Finished
	action := writeResultAction(entry, result, now, config)
	if action.Terminal {
		delete(cache, key)
	} else {
		entry.NextRetry = now.Add(retryDelay(config, entry.Message.MessageID, entry.Attempts))
		cache[key] = entry
	}
	cacheLock.Unlock()
	if action.Terminal {
		recordRetryTerminal(action, now, stats)
	}
}

func writeResultAction(entry retryCacheEntry, result WriteResult, now time.Time, config RetryConfig) retryAction {
	if !entry.Message.Deadline.IsZero() && !now.Before(entry.Message.Deadline) {
		return retryAction{Entry: entry, Terminal: true, Status: DeliveryExpired, Reason: DeliveryReasonDeadline}
	}
	lastAttempt := config.MaxAttempts > 0 && entry.Attempts >= config.MaxAttempts+1
	if result.Error != "" && (result.Permanent || lastAttempt) {
		return retryAction{Entry: entry, Terminal: true, Status: DeliveryFailed, Reason: DeliveryReasonWriteFailure}
	}
	return retryAction{Entry: entry}
}

func retryDelay(config RetryConfig, messageID MessageID, attempts int) time.Duration {
	base := float64(config.AckTimeout)
	maximum := float64(config.MaxRetryDelay)
	for attempt := 1; attempt < attempts && base < maximum; attempt++ {
		if base > maximum/config.BackoffMultiplier {
			base = maximum
		} else {
			base = base * config.BackoffMultiplier
		}
	}
	factor := 1.0
	if config.JitterFraction > 0 {
		digest := sha256.Sum256([]byte(fmt.Sprintf("%s:%d", messageID, attempts)))
		randomFraction := float64(binary.BigEndian.Uint64(digest[:8])) / float64(^uint64(0))
		factor = 1 - config.JitterFraction + 2*config.JitterFraction*randomFraction
	}
	delay := base * factor
	if delay > maximum {
		delay = maximum
	}
	return time.Duration(delay)
}

func recordRetryTerminal(action retryAction, now time.Time, stats *DeliveryStats) {
	if action.Status == DeliveryExpired {
		stats.addExpired()
	} else if action.Status == DeliveryRejected {
		stats.addRejected()
	} else {
		stats.addDropped()
	}
	if action.Reason == DeliveryReasonMaxAttempts {
		logDropped(action.Entry.Message, action.Entry.Attempts)
	}
	completeEntryDelivery(action.Entry, action.Status, action.Reason, now)
}

func completeEntryDelivery(entry retryCacheEntry, status DeliveryStatus, reason DeliveryReason, now time.Time) {
	if entry.Fragment != nil {
		entry.Fragment.complete(entry, status, reason, now)
		return
	}
	target, _ := entry.Message.Endpoint()
	result := DeliveryResult{SessionID: entry.Message.SessionID, MessageID: entry.Message.MessageID, Target: target, Status: status, Reason: reason, Attempts: entry.Attempts, Latency: now.Sub(entry.AcceptedAt), WriteError: entry.LastError}
	completeDelivery(entry.Delivery, result)
}

func finishPendingDeliveries(cache map[retryCacheKey]retryCacheEntry, cacheLock *sync.Mutex, now time.Time) {
	cacheLock.Lock()
	entries := make([]retryCacheEntry, 0, len(cache))
	for key, entry := range cache {
		entries = append(entries, entry)
		delete(cache, key)
	}
	cacheLock.Unlock()
	for _, entry := range entries {
		completeEntryDelivery(entry, DeliveryCanceled, DeliveryReasonServerShutdown, now)
	}
}

func handleRetryIncoming(ctx context.Context, message UdpMessage, seenCache *receivedMessageCache, reassembly *reassemblyCache, ordering *orderingCache, cache map[retryCacheKey]retryCacheEntry, cacheLock *sync.Mutex, config RetryConfig, appincoming, netoutgoing chan UdpMessage, stats *DeliveryStats, now time.Time) bool {
	if message.Type == ackType {
		entry, removed := removeAcknowledgedMessage(message, cache, cacheLock)
		if removed {
			stats.addAcked()
			completeEntryDelivery(entry, DeliveryAcknowledged, DeliveryReasonAcknowledgement, now)
		}
		return true
	}

	key := incomingMessageKey(message)
	if seenCache.has(key, config.DuplicateTTL, now) {
		stats.addDuplicate()
		logDuplicate(message)
	} else {
		accepted, ok := deliverIncomingMessage(ctx, message, reassembly, ordering, config, appincoming, now)
		if !ok {
			return false
		}
		if !accepted {
			return true
		}
		seenCache.remember(key, config.DuplicateTTL, now)
	}

	acknowledgement := acknowledgementForMessage(message, now)
	acknowledgement, err := applyMessageAuthentication(acknowledgement, config.AuthenticationKey)
	if err != nil {
		stats.addAuthenticationFailure()
		logAuthenticationFailure(acknowledgement, err)
		return true
	}
	select {
	case netoutgoing <- acknowledgement:
		return true
	case <-ctx.Done():
		return false
	}
}

// deliverIncomingMessage forwards an application message to appincoming.
// Fragments are collected until their group completes; only the assembled
// message reaches the application. With ordered delivery, messages pass
// through the per-peer hold-back queue first. accepted is false when the
// message (e.g. a rejected fragment) must not be acknowledged; ok is false
// only when ctx is cancelled mid-send, matching handleRetryIncoming's contract.
func deliverIncomingMessage(ctx context.Context, message UdpMessage, reassembly *reassemblyCache, ordering *orderingCache, config RetryConfig, appincoming chan UdpMessage, now time.Time) (bool, bool) {
	spanStart := message.Sequence
	if message.FragmentCount > 0 {
		assembled, start, complete, err := reassembly.add(message, config.ReassemblyTTL, now)
		if err != nil {
			logReassemblyFailure(message, err)
			return false, true
		}
		if !complete {
			return true, true
		}
		message = assembled
		spanStart = start
	}
	if !config.OrderedDelivery {
		if !sendToApp(ctx, appincoming, message) {
			return false, false
		}
		return true, true
	}
	for _, released := range ordering.add(message, spanStart, now) {
		if !sendToApp(ctx, appincoming, released) {
			return false, false
		}
	}
	return true, true
}

func sendToApp(ctx context.Context, appincoming chan UdpMessage, message UdpMessage) bool {
	select {
	case appincoming <- message:
		return true
	case <-ctx.Done():
		return false
	}
}

func acknowledgementForMessage(message UdpMessage, now time.Time) UdpMessage {
	return UdpMessage{Address: message.Address, Port: message.Port, Sequence: message.Sequence, Type: ackType, Cached: now, Version: message.Version, SessionID: message.SessionID, MessageID: message.MessageID}
}

func removeAcknowledgedMessage(message UdpMessage, cache map[retryCacheKey]retryCacheEntry, cacheLock *sync.Mutex) (retryCacheEntry, bool) {
	key := retryCacheKey{Sequence: message.Sequence, MessageID: message.MessageID}
	cacheLock.Lock()
	defer cacheLock.Unlock()
	entry, exists := cache[key]
	if !exists || !acknowledgementMatchesTarget(message, entry.Message) {
		return retryCacheEntry{}, false
	}
	delete(cache, key)
	return entry, true
}

func acknowledgementMatchesTarget(acknowledgement, outgoing UdpMessage) bool {
	if outgoing.Version != ProtocolLegacy && (acknowledgement.Version != outgoing.Version || acknowledgement.SessionID != outgoing.SessionID || acknowledgement.MessageID != outgoing.MessageID) {
		return false
	}
	if acknowledgement.Port != outgoing.Port {
		return false
	}
	targetIP := net.ParseIP(outgoing.Address)
	if targetIP == nil {
		return true
	}
	sourceIP := net.ParseIP(acknowledgement.Address)
	return sourceIP != nil && targetIP.Equal(sourceIP)
}

func incomingMessageKey(message UdpMessage) receivedMessageKey {
	return receivedMessageKey{Address: message.Address, Port: message.Port, Sequence: message.Sequence, SessionID: message.SessionID, MessageID: message.MessageID}
}

func rememberIncomingMessage(message UdpMessage, seenCache *receivedMessageCache, duplicateTTL time.Duration, now time.Time) bool {
	return seenCache.remember(incomingMessageKey(message), duplicateTTL, now)
}

// receivedMessageCache tracks recently delivered message identities. Entries
// share one TTL, so insertion order is expiry order and pruning pops expired
// queue heads instead of scanning every cached identity per inbound message.
type receivedMessageCache struct {
	entries map[receivedMessageKey]time.Time
	queue   []receivedMessageRecord
	popped  int
}

type receivedMessageRecord struct {
	key    receivedMessageKey
	seenAt time.Time
}

func newReceivedMessageCache() *receivedMessageCache {
	return &receivedMessageCache{entries: map[receivedMessageKey]time.Time{}}
}

func (cache *receivedMessageCache) has(key receivedMessageKey, duplicateTTL time.Duration, now time.Time) bool {
	cache.prune(duplicateTTL, now)
	_, exists := cache.entries[key]
	return exists
}

func (cache *receivedMessageCache) remember(key receivedMessageKey, duplicateTTL time.Duration, now time.Time) bool {
	cache.prune(duplicateTTL, now)
	_, exists := cache.entries[key]
	if exists {
		return false
	}
	cache.entries[key] = now
	oldCap := cap(cache.queue)
	cache.queue = append(cache.queue, receivedMessageRecord{key: key, seenAt: now})
	if cap(cache.queue) != oldCap {
		cache.popped = 0
	}
	return true
}

func (cache *receivedMessageCache) prune(duplicateTTL time.Duration, now time.Time) {
	for len(cache.queue) > 0 && now.Sub(cache.queue[0].seenAt) > duplicateTTL {
		record := cache.queue[0]
		cache.queue[0] = receivedMessageRecord{}
		cache.queue = cache.queue[1:]
		cache.popped++
		// Defensive: delete only the map entry this exact record created, so a
		// later re-add of the same key can never be removed by a stale record.
		if seenAt, exists := cache.entries[record.key]; exists && seenAt.Equal(record.seenAt) {
			delete(cache.entries, record.key)
		}
	}
	if len(cache.queue) == 0 {
		cache.queue = nil
		cache.popped = 0
		return
	}
	const minCompactPopped = 64
	if (cache.popped >= minCompactPopped && cache.popped >= len(cache.queue)) || (cap(cache.queue) >= minCompactPopped*2 && len(cache.queue)*4 <= cap(cache.queue)) {
		compacted := make([]receivedMessageRecord, len(cache.queue))
		copy(compacted, cache.queue)
		cache.queue = compacted
		cache.popped = 0
	}
}

func queueOutgoingRequest(ctx context.Context, config RetryConfig, sessionID SessionID, sequences *peerSequenceTracker, request outboundRequest, cache map[retryCacheKey]retryCacheEntry, cacheLock *sync.Mutex, netoutgoing chan UdpMessage, stats *DeliveryStats) bool {
	now := time.Now()
	limit := fragmentPayloadLimit(config)
	if len(request.Message.Data) <= limit {
		return queuePreparedMessage(ctx, config, sessionID, sequences, request.Message, request.Delivery, nil, cache, cacheLock, netoutgoing, stats, now)
	}
	fragmentCount := 1 + (len(request.Message.Data)-1)/limit
	pending, available := pendingCapacity(cache, cacheLock, config.MaxPending)
	if fragmentCount > available {
		err := fmt.Errorf("queue fragmented retry UDP message %q to %s:%d failed: expected %d free pending slots for %d-byte payload at %d bytes per fragment, available %d of limit %d with %d pending messages", request.Message.MessageID, request.Message.Address, request.Message.Port, fragmentCount, len(request.Message.Data), limit, available, config.MaxPending, pending)
		rejectOutgoingEntry(retryCacheEntry{Message: request.Message, AcceptedAt: now, Delivery: request.Delivery}, err, DeliveryReasonPendingLimit, now, stats)
		return true
	}

	fragments, err := fragmentOutgoingMessage(request.Message, limit)
	if err != nil {
		rejectOutgoingEntry(retryCacheEntry{Message: request.Message, AcceptedAt: now, Delivery: request.Delivery}, err, DeliveryReasonInvalidMessage, now, stats)
		return true
	}
	var group *fragmentGroupDelivery
	if request.Delivery != nil {
		group = newFragmentGroupDelivery(request.Delivery, len(fragments), now)
	}
	for _, fragment := range fragments {
		if !queuePreparedMessage(ctx, config, sessionID, sequences, fragment, nil, group, cache, cacheLock, netoutgoing, stats, now) {
			return false
		}
	}
	return true
}

func pendingCapacity(cache map[retryCacheKey]retryCacheEntry, cacheLock *sync.Mutex, maximum int) (int, int) {
	cacheLock.Lock()
	defer cacheLock.Unlock()
	pending := len(cache)
	return pending, maximum - pending
}

func queuePreparedMessage(ctx context.Context, config RetryConfig, sessionID SessionID, sequences *peerSequenceTracker, message UdpMessage, delivery *Delivery, group *fragmentGroupDelivery, cache map[retryCacheKey]retryCacheEntry, cacheLock *sync.Mutex, netoutgoing chan UdpMessage, stats *DeliveryStats, now time.Time) bool {
	prepared, err := prepareOutgoingMessage(message, config, sessionID, sequences, now)
	if err != nil {
		rejectOutgoingEntry(retryCacheEntry{Message: prepared, AcceptedAt: now, Delivery: delivery, Fragment: group}, err, DeliveryReasonInvalidMessage, now, stats)
		return true
	}
	entry := retryCacheEntry{Message: prepared, AcceptedAt: now, Attempts: 1, InFlight: true, Delivery: delivery, Fragment: group}
	key := retryCacheKey{Sequence: prepared.Sequence, MessageID: prepared.MessageID}
	cacheLock.Lock()
	pending := len(cache)
	if pending >= config.MaxPending {
		cacheLock.Unlock()
		err = fmt.Errorf("queue retry UDP message %q to %s:%d failed: pending limit %d reached with %d messages", prepared.MessageID, prepared.Address, prepared.Port, config.MaxPending, pending)
		rejectOutgoingEntry(retryCacheEntry{Message: prepared, AcceptedAt: now, Delivery: delivery, Fragment: group}, err, DeliveryReasonPendingLimit, now, stats)
		return true
	}
	cache[key] = entry
	cacheLock.Unlock()
	select {
	case netoutgoing <- prepared:
		return true
	case <-ctx.Done():
		removeQueuedMessage(prepared, cache, cacheLock)
		completeEntryDelivery(entry, DeliveryCanceled, DeliveryReasonServerShutdown, time.Now())
		return false
	}
}

func prepareOutgoingMessage(message UdpMessage, config RetryConfig, sessionID SessionID, sequences *peerSequenceTracker, now time.Time) (UdpMessage, error) {
	message.Version = config.WireVersion
	message.SessionID = sessionID
	message.Type = ""
	message.Cached = now
	if message.MessageID == "" {
		messageID, err := newMessageID()
		if err != nil {
			return message, err
		}
		message.MessageID = messageID
	}
	if message.Deadline.IsZero() && config.DeliveryTimeout > 0 {
		message.Deadline = now.Add(config.DeliveryTimeout)
	} else if !message.Deadline.IsZero() && !message.Deadline.After(now) {
		return message, fmt.Errorf("queue retry UDP message %q failed: expected deadline after %v, received %v", message.MessageID, now, message.Deadline)
	}
	if message.Address == "" {
		return message, fmt.Errorf("queue retry UDP message %q failed: expected nonempty target address", message.MessageID)
	}
	if sequences == nil {
		sequences = defaultPeerSequences
	}
	message.Sequence = sequences.next(message.Address, message.Port)
	authenticated, err := applyMessageAuthentication(message, config.AuthenticationKey)
	if err != nil {
		return message, err
	}
	_, err = encodeUDPMessage(authenticated)
	return authenticated, err
}

func rejectOutgoingEntry(entry retryCacheEntry, err error, reason DeliveryReason, now time.Time, stats *DeliveryStats) {
	stats.addRejected()
	logRejectedMessage(entry.Message, err)
	entry.LastError = err.Error()
	completeEntryDelivery(entry, DeliveryRejected, reason, now)
}

func removeQueuedMessage(message UdpMessage, cache map[retryCacheKey]retryCacheEntry, cacheLock *sync.Mutex) {
	key := retryCacheKey{Sequence: message.Sequence, MessageID: message.MessageID}
	cacheLock.Lock()
	defer cacheLock.Unlock()
	entry, exists := cache[key]
	if exists && entry.Message.MessageID == message.MessageID {
		delete(cache, key)
	}
}
