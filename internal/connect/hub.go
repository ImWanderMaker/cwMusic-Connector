// SPDX-License-Identifier: AGPL-3.0-only
package connect

import (
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"time"
)

type client struct {
	accountID, deviceID, sessionID string
	ws                             *wsConn
}

type transferState struct {
	id, fromID, targetID, requesterID, commandID string
	expiresMs                                    int64
	stage                                        string // 단계: prepare, freeze, commit
	positionMs                                   int64
	entryID                                      string
}

type chunkSet struct {
	transferID string
	total      int
	parts      map[int][]QueueItem
	updatedMs  int64
}

type Hub struct {
	s       *Server
	mu      sync.Mutex
	clients map[string]map[string]*client // 계정 -> 기기 -> 클라이언트
	// 계정별 런타임 상태
	seenCmd   map[string]map[string]json.RawMessage // 계정 -> 명령 ID -> 최종 결과 메시지
	transfers map[string]*transferState
	chunks    map[string]*chunkSet // 계정|세션|전환ID
	pending   map[string]*pendingCmd
}

type pendingCmd struct {
	accountID, requesterID, commandID string
	createdMs                         int64
}

func NewHub(s *Server) *Hub {
	return &Hub{s: s, clients: map[string]map[string]*client{},
		seenCmd: map[string]map[string]json.RawMessage{},
		transfers: map[string]*transferState{}, chunks: map[string]*chunkSet{},
		pending: map[string]*pendingCmd{}}
}

func (h *Hub) isOnline(accID, devID string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.clients[accID] != nil && h.clients[accID][devID] != nil
}

func (h *Hub) onlineCount() (users, devices int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, devs := range h.clients {
		if len(devs) > 0 {
			users++
			devices += len(devs)
		}
	}
	return
}

func (h *Hub) deviceList(accID string) []map[string]interface{} {
	h.s.store.mu.Lock()
	var devs []*Device
	for _, d := range h.s.store.DB.Devices {
		if d.AccountID == accID {
			devs = append(devs, d)
		}
	}
	h.s.store.mu.Unlock()
	out := []map[string]interface{}{}
	for _, d := range devs {
		if h.isOnline(accID, d.DeviceID) {
			out = append(out, h.s.deviceJSON(accID, d))
		}
	}
	return out
}

func (h *Hub) send(accID, devID string, msg map[string]interface{}) {
	h.mu.Lock()
	c := h.clients[accID][devID]
	h.mu.Unlock()
	if c == nil {
		return
	}
	data, _ := json.Marshal(msg)
	_ = c.ws.writeText(data)
}

func (h *Hub) broadcast(accID string, msg map[string]interface{}) {
	h.mu.Lock()
	var targets []*client
	for _, c := range h.clients[accID] {
		targets = append(targets, c)
	}
	h.mu.Unlock()
	data, _ := json.Marshal(msg)
	for _, c := range targets {
		_ = c.ws.writeText(data)
	}
}

func (h *Hub) serverMsg(accID, typ string, payload interface{}, replyTo string) map[string]interface{} {
	h.s.store.mu.Lock()
	p := h.s.playbackLocked(accID)
	msg := map[string]interface{}{
		"v": 1, "type": typ, "id": newUUID(), "epoch": p.Epoch,
		"seq": p.Seq, "serverTimeMs": nowMs(), "payload": payload,
	}
	h.s.store.mu.Unlock()
	if replyTo != "" {
		msg["replyTo"] = replyTo
	}
	return msg
}

func (h *Hub) broadcastState(accID string) {
	h.s.store.mu.Lock()
	p := h.s.playbackLocked(accID)
	p.Seq++
	snap := h.s.snapshotLocked(accID)
	_ = h.s.store.SaveLocked()
	h.s.store.mu.Unlock()
	snap["devices"] = h.deviceList(accID)
	h.broadcast(accID, h.serverMsg(accID, "state", snap, ""))
}

func (h *Hub) sendSnapshot(accID, devID string) {
	h.s.store.mu.Lock()
	snap := h.s.snapshotLocked(accID)
	h.s.store.mu.Unlock()
	snap["devices"] = h.deviceList(accID)
	h.send(accID, devID, h.serverMsg(accID, "snapshot", snap, ""))
}

func (h *Hub) disconnect(accID, devID string, code int) {
	h.mu.Lock()
	c := h.clients[accID][devID]
	if c != nil {
		delete(h.clients[accID], devID)
	}
	h.mu.Unlock()
	if c != nil {
		_ = c.ws.writeClose(code)
		c.ws.close()
		h.onDisconnect(accID, devID)
	}
}

func (h *Hub) disconnectOthers(accID, keepDev string, code int) {
	h.mu.Lock()
	var devs []string
	for devID := range h.clients[accID] {
		if devID != keepDev {
			devs = append(devs, devID)
		}
	}
	h.mu.Unlock()
	for _, d := range devs {
		h.disconnect(accID, d, code)
	}
}

func (h *Hub) onDisconnect(accID, devID string) {
	h.s.store.mu.Lock()
	if d := h.s.store.DB.Devices[deviceKey(accID, devID)]; d != nil {
		d.LastSeenMs = nowMs()
	}
	p := h.s.playbackLocked(accID)
	if p.OutputID == devID {
		// 대기열과 위치를 보존하고, 다른 곳에서 자동 재생하지 않는다(명세 7.8).
		p.OutputID = ""
		p.OutputRev++
	}
	_ = h.s.store.SaveLocked()
	h.s.store.mu.Unlock()
	h.broadcastState(accID)
}

// ---- WebSocket 엔드포인트 ----

func (s *Server) handleEvents(w http.ResponseWriter, r *http.Request) {
	proto := r.Header.Get("Sec-WebSocket-Protocol")
	if proto != "" && !strings.Contains(proto, "cwmusic.v1") {
		writeErr(w, 400, "VERSION_UNSUPPORTED")
		return
	}
	token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	ctx := s.lookupSession(token)
	if ctx == nil {
		writeErr(w, 401, "SESSION_REVOKED")
		return
	}
	if ctx.sessionID == "expired" {
		writeErr(w, 401, "AUTH_EXPIRED")
		return
	}
	// 등록된 기기가 세션과 일치해야 한다.
	s.store.mu.Lock()
	registered := s.store.DB.Devices[deviceKey(ctx.accountID, ctx.deviceID)] != nil
	s.store.mu.Unlock()
	if !registered {
		writeErr(w, 403, "FORBIDDEN")
		return
	}
	ws, err := wsUpgrade(w, r, "cwmusic.v1")
	if err != nil {
		return
	}
	c := &client{accountID: ctx.accountID, deviceID: ctx.deviceID, sessionID: ctx.sessionID, ws: ws}
	h := s.hub
	h.mu.Lock()
	if h.clients[ctx.accountID] == nil {
		h.clients[ctx.accountID] = map[string]*client{}
	}
	old := h.clients[ctx.accountID][ctx.deviceID]
	h.clients[ctx.accountID][ctx.deviceID] = c
	h.mu.Unlock()
	if old != nil {
		old.ws.close()
	}
	// 살아 있는 출력 기기가 없을 때 처음 붙은 기기가 출력 기기가 되고(일시정지 복원),
	// 출력 기기가 살아 있으면 새로 붙은 기기는 리모컨이 된다(명세 3).
	s.store.mu.Lock()
	p := s.playbackLocked(ctx.accountID)
	if p.OutputID == "" || !h.isOnline(ctx.accountID, p.OutputID) {
		if p.OutputID != ctx.deviceID {
			p.OutputID = ctx.deviceID
			p.OutputRev++
		}
	}
	if d := s.store.DB.Devices[deviceKey(ctx.accountID, ctx.deviceID)]; d != nil {
		d.LastSeenMs = nowMs()
	}
	_ = s.store.SaveLocked()
	s.store.mu.Unlock()

	h.sendSnapshot(ctx.accountID, ctx.deviceID)
	h.broadcastState(ctx.accountID)

	// 하트비트: 30초마다 핑, 읽기 마감 60초(명세 7.7).
	done := make(chan struct{})
	go func() {
		t := time.NewTicker(30 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-done:
				return
			case <-t.C:
				if err := ws.writePing(); err != nil {
					ws.close()
					return
				}
			}
		}
	}()
	defer close(done)
	for {
		ws.setReadDeadline(time.Now().Add(60 * time.Second))
		data, err := ws.readMessage()
		if err != nil {
			break
		}
		h.handleMessage(c, data)
	}
	h.mu.Lock()
	if h.clients[ctx.accountID][ctx.deviceID] == c {
		delete(h.clients[ctx.accountID], ctx.deviceID)
		h.mu.Unlock()
		h.onDisconnect(ctx.accountID, ctx.deviceID)
	} else {
		h.mu.Unlock()
	}
	ws.close()
}

type wsMessage struct {
	V       int             `json:"v"`
	Type    string          `json:"type"`
	ID      string          `json:"id"`
	Epoch   *int64          `json:"epoch"`
	BaseRev *int64          `json:"baseRev"`
	ReplyTo string          `json:"replyTo"`
	Payload json.RawMessage `json:"payload"`
}

func (h *Hub) reject(c *client, cmdID, code string, retryable bool) {
	h.send(c.accountID, c.deviceID, h.serverMsg(c.accountID, "rejected",
		map[string]interface{}{"code": code, "retryable": retryable}, cmdID))
}

func (h *Hub) handleMessage(c *client, data []byte) {
	var msg wsMessage
	if err := json.Unmarshal(data, &msg); err != nil || msg.V != 1 || !isUUID(msg.ID) {
		h.send(c.accountID, c.deviceID, h.serverMsg(c.accountID, "error",
			map[string]interface{}{"code": "INVALID_PAYLOAD", "retryable": false}, msg.ID))
		return
	}
	// 기기 생존 시각을 갱신한다.
	h.s.store.mu.Lock()
	if d := h.s.store.DB.Devices[deviceKey(c.accountID, c.deviceID)]; d != nil {
		d.LastSeenMs = nowMs()
	}
	h.s.store.mu.Unlock()

	switch msg.Type {
	case "sync.request":
		h.sendSnapshot(c.accountID, c.deviceID)
	case "command":
		h.handleCommand(c, msg)
	case "queue.chunk":
		h.handleChunk(c, msg)
	case "playback":
		h.handlePlayback(c, msg)
	case "result":
		h.handleResult(c, msg)
	case "ready":
		h.handleReady(c, msg)
	case "frozen":
		h.handleFrozen(c, msg)
	case "playing":
		h.handlePlaying(c, msg)
	default:
		h.reject(c, msg.ID, "UNSUPPORTED", false)
	}
}

func (h *Hub) handlePlayback(c *client, msg wsMessage) {
	var payload struct {
		OutputRev int64           `json:"outputRev"`
		Playback  json.RawMessage `json:"playback"`
	}
	// {outputRev, playback:{...}} 형태와 재생 객체 자체를 모두 받는다.
	var probe map[string]json.RawMessage
	_ = json.Unmarshal(msg.Payload, &probe)
	playbackRaw := msg.Payload
	if inner, ok := probe["playback"]; ok {
		playbackRaw = inner
		_ = json.Unmarshal(msg.Payload, &payload)
	}
	h.s.store.mu.Lock()
	p := h.s.playbackLocked(c.accountID)
	if p.OutputID != c.deviceID {
		h.s.store.mu.Unlock()
		h.reject(c, msg.ID, "NOT_OUTPUT", false)
		return
	}
	p.StateJSON = playbackRaw
	p.SavedMs = nowMs()
	var pb struct {
		EntryID    string `json:"entryId"`
		PositionMs int64  `json:"positionMs"`
		Status     string `json:"status"`
	}
	_ = json.Unmarshal(playbackRaw, &pb)
	p.CurrentEntryID = pb.EntryID
	p.PositionMs = pb.PositionMs
	_ = h.s.store.SaveLocked()
	h.s.store.mu.Unlock()
	// 세션 수명을 위한 사용자 활동: 실제 재생 보고만 센다.
	if pb.Status == "playing" {
		h.touchActivity(c)
	}
	h.broadcastState(c.accountID)
}

func (h *Hub) touchActivity(c *client) {
	h.s.store.mu.Lock()
	if ses := h.s.store.DB.Sessions[c.sessionID]; ses != nil {
		ses.ActiveMs = nowMs()
	}
	_ = h.s.store.SaveLocked()
	h.s.store.mu.Unlock()
}

var commandOps = map[string]bool{
	"play": true, "pause": true, "stop": true, "next": true, "previous": true,
	"seek": true, "volume": true, "mute": true, "speed": true, "repeat": true,
	"shuffle": true, "loop": true, "timer": true, "transfer": true,
	"queue.replace": true, "queue.insert": true, "queue.move": true,
	"queue.remove": true, "queue.clear": true,
}

func validateItems(items []QueueItem) bool {
	seen := map[string]bool{}
	for _, it := range items {
		if !isUUID(it.EntryID) || it.SongID == "" || seen[it.EntryID] {
			return false
		}
		seen[it.EntryID] = true
		switch it.Source {
		case "manual", "context", "recommendation", "":
		default:
			return false
		}
	}
	return true
}

func (h *Hub) handleChunk(c *client, msg wsMessage) {
	var payload struct {
		TransferID string      `json:"transferId"`
		Index      int         `json:"index"`
		Total      int         `json:"total"`
		Items      []QueueItem `json:"items"`
	}
	if err := json.Unmarshal(msg.Payload, &payload); err != nil ||
		payload.TransferID == "" || payload.Total <= 0 || payload.Total > 100 ||
		payload.Index < 0 || payload.Index >= payload.Total || !validateItems(payload.Items) {
		h.reject(c, msg.ID, "INVALID_PAYLOAD", false)
		return
	}
	key := c.accountID + "|" + c.sessionID + "|" + payload.TransferID
	h.mu.Lock()
	cs := h.chunks[key]
	if cs == nil {
		cs = &chunkSet{transferID: payload.TransferID, total: payload.Total, parts: map[int][]QueueItem{}}
		h.chunks[key] = cs
	}
	if cs.total != payload.Total {
		h.mu.Unlock()
		h.reject(c, msg.ID, "INCOMPLETE_QUEUE", false)
		return
	}
	cs.parts[payload.Index] = payload.Items
	cs.updatedMs = nowMs()
	h.mu.Unlock()
	h.send(c.accountID, c.deviceID, h.serverMsg(c.accountID, "ack",
		map[string]string{"status": "accepted"}, msg.ID))
}

func (h *Hub) assembleChunks(c *client, transferID string) ([]QueueItem, bool) {
	key := c.accountID + "|" + c.sessionID + "|" + transferID
	h.mu.Lock()
	defer h.mu.Unlock()
	cs := h.chunks[key]
	if cs == nil || len(cs.parts) != cs.total {
		return nil, false
	}
	var items []QueueItem
	for i := 0; i < cs.total; i++ {
		part, ok := cs.parts[i]
		if !ok {
			return nil, false
		}
		items = append(items, part...)
	}
	delete(h.chunks, key)
	return items, validateItems(items)
}

func (h *Hub) handleCommand(c *client, msg wsMessage) {
	var payload struct {
		Op            string      `json:"op"`
		TargetID      string      `json:"targetId"`
		Items         []QueueItem `json:"items"`
		TransferID    string      `json:"transferId"`
		EntryID       string      `json:"entryId"`
		EntryIDs      []string    `json:"entryIds"`
		BeforeEntryID *string     `json:"beforeEntryId"`
	}
	if err := json.Unmarshal(msg.Payload, &payload); err != nil || !commandOps[payload.Op] {
		h.reject(c, msg.ID, "UNSUPPORTED", false)
		return
	}
	// 중복 제거: 같은 명령 ID면 이전 결과만 반환한다(명세 8.5.4).
	h.mu.Lock()
	if h.seenCmd[c.accountID] == nil {
		h.seenCmd[c.accountID] = map[string]json.RawMessage{}
	}
	if prev, ok := h.seenCmd[c.accountID][msg.ID]; ok {
		h.mu.Unlock()
		h.mu.Lock()
		target := h.clients[c.accountID][c.deviceID]
		h.mu.Unlock()
		if target != nil {
			_ = target.ws.writeText(prev)
		}
		return
	}
	h.mu.Unlock()

	h.s.store.mu.Lock()
	p := h.s.playbackLocked(c.accountID)
	epoch, outputID, outputRev, queueRev := p.Epoch, p.OutputID, p.OutputRev, p.QueueRev
	h.s.store.mu.Unlock()
	if msg.Epoch == nil || *msg.Epoch != epoch {
		h.reject(c, msg.ID, "STALE_EPOCH", false)
		return
	}
	isQueue := strings.HasPrefix(payload.Op, "queue.")
	if msg.BaseRev != nil {
		want := outputRev
		if isQueue {
			want = queueRev
		}
		if *msg.BaseRev != want {
			h.reject(c, msg.ID, "STALE_REV", false)
			return
		}
	}
	h.touchActivity(c)
	h.send(c.accountID, c.deviceID, h.serverMsg(c.accountID, "ack",
		map[string]string{"status": "accepted"}, msg.ID))

	if payload.Op == "transfer" {
		h.startTransfer(c, msg, payload.TargetID)
		return
	}
	if isQueue {
		h.applyQueueCommand(c, msg, payload.Op, payload.Items, payload.TransferID,
			payload.EntryID, payload.EntryIDs, payload.BeforeEntryID)
		return
	}
	// 재생 명령은 출력 기기로 간다.
	if outputID == "" || !h.isOnline(c.accountID, outputID) {
		h.reject(c, msg.ID, "TARGET_OFFLINE", true)
		return
	}
	if outputID == c.deviceID {
		// 출력 기기가 자기 자신에게 명령하면 같은 경로로 로컬 실행한다.
		h.send(c.accountID, outputID, h.serverMsg(c.accountID, "execute",
			json.RawMessage(msg.Payload), msg.ID))
	} else {
		h.send(c.accountID, outputID, h.serverMsg(c.accountID, "execute",
			json.RawMessage(msg.Payload), msg.ID))
	}
	h.mu.Lock()
	h.pending[msg.ID] = &pendingCmd{accountID: c.accountID, requesterID: c.deviceID,
		commandID: msg.ID, createdMs: nowMs()}
	h.mu.Unlock()
	// 결과 시간 초과: RESULT_UNKNOWN으로 처리하고, 적용 안 됐다고 가정하지 않는다.
	go func(cmdID, accID, requester string) {
		time.Sleep(10 * time.Second)
		h.mu.Lock()
		_, still := h.pending[cmdID]
		delete(h.pending, cmdID)
		h.mu.Unlock()
		if still {
			h.send(accID, requester, h.serverMsg(accID, "rejected",
				map[string]interface{}{"code": "RESULT_UNKNOWN", "retryable": false}, cmdID))
		}
	}(msg.ID, c.accountID, c.deviceID)
}

func (h *Hub) rememberResult(accID, cmdID string, msg map[string]interface{}) {
	data, _ := json.Marshal(msg)
	h.mu.Lock()
	if h.seenCmd[accID] == nil {
		h.seenCmd[accID] = map[string]json.RawMessage{}
	}
	h.seenCmd[accID][cmdID] = data
	if len(h.seenCmd[accID]) > 1000 {
		h.seenCmd[accID] = map[string]json.RawMessage{cmdID: data}
	}
	h.mu.Unlock()
}

func (h *Hub) applied(c *client, cmdID string) {
	h.s.store.mu.Lock()
	p := h.s.playbackLocked(c.accountID)
	payload := map[string]interface{}{"outputRev": p.OutputRev, "queueRev": p.QueueRev}
	h.s.store.mu.Unlock()
	msg := h.serverMsg(c.accountID, "applied", payload, cmdID)
	h.rememberResult(c.accountID, cmdID, msg)
	h.send(c.accountID, c.deviceID, msg)
}

func (h *Hub) applyQueueCommand(c *client, msg wsMessage, op string, items []QueueItem,
	transferID, entryID string, entryIDs []string, before *string) {
	if transferID != "" && len(items) == 0 {
		assembled, ok := h.assembleChunks(c, transferID)
		if !ok {
			h.reject(c, msg.ID, "INCOMPLETE_QUEUE", false)
			return
		}
		items = assembled
	}
	h.s.store.mu.Lock()
	queue := h.s.store.DB.Queues[c.accountID]
	p := h.s.playbackLocked(c.accountID)
	switch op {
	case "queue.replace":
		if len(items) == 0 || !validateItems(items) {
			h.s.store.mu.Unlock()
			h.reject(c, msg.ID, "INVALID_PAYLOAD", false)
			return
		}
		queue = items
		if entryID != "" {
			p.CurrentEntryID = entryID
		}
	case "queue.insert":
		if !validateItems(items) {
			h.s.store.mu.Unlock()
			h.reject(c, msg.ID, "INVALID_PAYLOAD", false)
			return
		}
		queue = insertBefore(queue, items, before)
	case "queue.move":
		queue = moveEntries(queue, entryIDs, before)
	case "queue.remove":
		if len(entryIDs) == 0 {
			h.s.store.mu.Unlock()
			h.reject(c, msg.ID, "INVALID_PAYLOAD", false)
			return
		}
		remove := map[string]bool{}
		for _, id := range entryIDs {
			remove[id] = true
		}
		var kept []QueueItem
		for _, it := range queue {
			if !remove[it.EntryID] {
				kept = append(kept, it)
			}
		}
		queue = kept
	case "queue.clear":
		queue = nil
		p.CurrentEntryID = ""
		p.PositionMs = 0
		p.StateJSON = nil
	}
	h.s.store.DB.Queues[c.accountID] = queue
	p.QueueRev++
	p.SavedMs = nowMs()
	_ = h.s.store.SaveLocked()
	outputID := p.OutputID
	h.s.store.mu.Unlock()

	h.applied(c, msg.ID)
	h.broadcastState(c.accountID)
	// 재생이 필요한 대기열 변경도 출력 기기에서 실행한다.
	if outputID != "" && h.isOnline(c.accountID, outputID) {
		h.send(c.accountID, outputID, h.serverMsg(c.accountID, "execute",
			json.RawMessage(msg.Payload), msg.ID))
	}
}

func insertBefore(queue, items []QueueItem, before *string) []QueueItem {
	if before == nil {
		return append(queue, items...)
	}
	for i, it := range queue {
		if it.EntryID == *before {
			out := append([]QueueItem{}, queue[:i]...)
			out = append(out, items...)
			return append(out, queue[i:]...)
		}
	}
	return append(queue, items...)
}

func moveEntries(queue []QueueItem, entryIDs []string, before *string) []QueueItem {
	move := map[string]bool{}
	for _, id := range entryIDs {
		move[id] = true
	}
	var moving, rest []QueueItem
	byID := map[string]QueueItem{}
	for _, it := range queue {
		byID[it.EntryID] = it
		if !move[it.EntryID] {
			rest = append(rest, it)
		}
	}
	for _, id := range entryIDs {
		if it, ok := byID[id]; ok {
			moving = append(moving, it)
		}
	}
	return insertBefore(rest, moving, before)
}

func (h *Hub) handleResult(c *client, msg wsMessage) {
	var payload struct {
		OK       bool            `json:"ok"`
		Code     string          `json:"code"`
		Playback json.RawMessage `json:"playback"`
	}
	_ = json.Unmarshal(msg.Payload, &payload)
	h.mu.Lock()
	pend := h.pending[msg.ReplyTo]
	delete(h.pending, msg.ReplyTo)
	h.mu.Unlock()
	if pend == nil {
		return
	}
	if payload.OK {
		if len(payload.Playback) > 0 {
			h.s.store.mu.Lock()
			p := h.s.playbackLocked(c.accountID)
			if p.OutputID == c.deviceID {
				p.StateJSON = payload.Playback
				p.SavedMs = nowMs()
			}
			_ = h.s.store.SaveLocked()
			h.s.store.mu.Unlock()
		}
		requester := &client{accountID: pend.accountID, deviceID: pend.requesterID}
		h.applied(requester, pend.commandID)
		h.broadcastState(c.accountID)
	} else {
		code := payload.Code
		if code == "" {
			code = "OUTPUT_FAILED"
		}
		h.send(pend.accountID, pend.requesterID, h.serverMsg(pend.accountID, "rejected",
			map[string]interface{}{"code": code, "retryable": false}, pend.commandID))
	}
}

// ---- 전환(prepare -> ready -> freeze/frozen -> commit -> playing) ----

func (h *Hub) startTransfer(c *client, msg wsMessage, targetID string) {
	if !isUUID(targetID) || targetID == c.deviceID && false {
		h.reject(c, msg.ID, "INVALID_PAYLOAD", false)
		return
	}
	h.mu.Lock()
	if _, busy := h.transfers[c.accountID]; busy {
		h.mu.Unlock()
		h.reject(c, msg.ID, "BUSY", true)
		return
	}
	h.mu.Unlock()
	if !h.isOnline(c.accountID, targetID) {
		h.reject(c, msg.ID, "TARGET_OFFLINE", true)
		return
	}
	h.s.store.mu.Lock()
	p := h.s.playbackLocked(c.accountID)
	fromID, entryID, pos, queueRev := p.OutputID, p.CurrentEntryID, p.PositionMs, p.QueueRev
	h.s.store.mu.Unlock()
	tr := &transferState{id: newUUID(), fromID: fromID, targetID: targetID,
		requesterID: c.deviceID, commandID: msg.ID, stage: "prepare",
		expiresMs: nowMs() + 10*1000, positionMs: pos, entryID: entryID}
	h.mu.Lock()
	h.transfers[c.accountID] = tr
	h.mu.Unlock()
	h.send(c.accountID, targetID, h.serverMsg(c.accountID, "prepare", map[string]interface{}{
		"transferId": tr.id, "entryId": entryID, "queueRev": queueRev,
		"positionMs": pos, "expiresAtMs": tr.expiresMs,
	}, msg.ID))
	go func(accID, transferID string) {
		time.Sleep(10 * time.Second)
		h.mu.Lock()
		cur := h.transfers[accID]
		if cur != nil && cur.id == transferID && cur.stage == "prepare" {
			delete(h.transfers, accID)
			h.mu.Unlock()
			h.send(accID, cur.requesterID, h.serverMsg(accID, "rejected",
				map[string]interface{}{"code": "TRANSFER_TIMEOUT", "retryable": true}, cur.commandID))
			h.send(accID, cur.targetID, h.serverMsg(accID, "cancel",
				map[string]string{"transferId": transferID, "code": "TRANSFER_TIMEOUT"}, cur.commandID))
			return
		}
		h.mu.Unlock()
	}(c.accountID, tr.id)
}

func (h *Hub) handleReady(c *client, msg wsMessage) {
	var payload struct {
		TransferID string `json:"transferId"`
		OK         bool   `json:"ok"`
		Code       string `json:"code"`
	}
	_ = json.Unmarshal(msg.Payload, &payload)
	h.mu.Lock()
	tr := h.transfers[c.accountID]
	if tr == nil || tr.id != payload.TransferID || tr.targetID != c.deviceID || tr.stage != "prepare" {
		h.mu.Unlock()
		return // 만료됐거나 모르는 ready는 무시한다
	}
	if !payload.OK {
		delete(h.transfers, c.accountID)
		h.mu.Unlock()
		h.send(c.accountID, tr.requesterID, h.serverMsg(c.accountID, "rejected",
			map[string]interface{}{"code": "OUTPUT_FAILED", "retryable": true}, tr.commandID))
		return
	}
	tr.stage = "freeze"
	h.mu.Unlock()
	if tr.fromID == "" || tr.fromID == tr.targetID || !h.isOnline(c.accountID, tr.fromID) {
		h.commitTransfer(c.accountID, tr, nil)
		return
	}
	h.send(c.accountID, tr.fromID, h.serverMsg(c.accountID, "freeze",
		map[string]string{"transferId": tr.id}, tr.commandID))
	go func(accID, transferID string) {
		time.Sleep(5 * time.Second)
		h.mu.Lock()
		cur := h.transfers[accID]
		if cur != nil && cur.id == transferID && cur.stage == "freeze" {
			h.mu.Unlock()
			h.commitTransfer(accID, cur, nil)
			return
		}
		h.mu.Unlock()
	}(c.accountID, tr.id)
}

func (h *Hub) handleFrozen(c *client, msg wsMessage) {
	var payload struct {
		TransferID string          `json:"transferId"`
		Playback   json.RawMessage `json:"playback"`
	}
	_ = json.Unmarshal(msg.Payload, &payload)
	h.mu.Lock()
	tr := h.transfers[c.accountID]
	h.mu.Unlock()
	if tr == nil || tr.id != payload.TransferID || tr.fromID != c.deviceID {
		return
	}
	h.commitTransfer(c.accountID, tr, payload.Playback)
}

func (h *Hub) commitTransfer(accID string, tr *transferState, finalPlayback json.RawMessage) {
	h.mu.Lock()
	cur := h.transfers[accID]
	if cur == nil || cur.id != tr.id {
		h.mu.Unlock()
		return
	}
	cur.stage = "commit"
	h.mu.Unlock()
	h.s.store.mu.Lock()
	p := h.s.playbackLocked(accID)
	p.OutputID = tr.targetID
	p.OutputRev++
	if len(finalPlayback) > 0 {
		p.StateJSON = finalPlayback
		var pb struct {
			PositionMs int64 `json:"positionMs"`
		}
		_ = json.Unmarshal(finalPlayback, &pb)
		p.PositionMs = pb.PositionMs
	}
	outputRev := p.OutputRev
	var playback interface{}
	if len(p.StateJSON) > 0 {
		_ = json.Unmarshal(p.StateJSON, &playback)
	}
	_ = h.s.store.SaveLocked()
	h.s.store.mu.Unlock()
	h.send(accID, tr.targetID, h.serverMsg(accID, "commit", map[string]interface{}{
		"transferId": tr.id, "outputRev": outputRev, "playback": playback,
	}, tr.commandID))
	h.broadcastState(accID)
}

func (h *Hub) handlePlaying(c *client, msg wsMessage) {
	var payload struct {
		TransferID string          `json:"transferId"`
		Playback   json.RawMessage `json:"playback"`
	}
	_ = json.Unmarshal(msg.Payload, &payload)
	h.mu.Lock()
	tr := h.transfers[c.accountID]
	if tr != nil && tr.id == payload.TransferID && tr.targetID == c.deviceID {
		delete(h.transfers, c.accountID)
	} else {
		tr = nil
	}
	h.mu.Unlock()
	if tr == nil {
		return
	}
	if len(payload.Playback) > 0 {
		h.s.store.mu.Lock()
		p := h.s.playbackLocked(c.accountID)
		p.StateJSON = payload.Playback
		p.SavedMs = nowMs()
		_ = h.s.store.SaveLocked()
		h.s.store.mu.Unlock()
	}
	requester := &client{accountID: c.accountID, deviceID: tr.requesterID}
	h.applied(requester, tr.commandID)
	h.broadcastState(c.accountID)
}
