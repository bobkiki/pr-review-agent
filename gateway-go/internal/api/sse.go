package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"github.com/bobkiki/pr-review-agent/gateway-go/internal/events"
	"github.com/bobkiki/pr-review-agent/gateway-go/internal/model"
	"github.com/bobkiki/pr-review-agent/gateway-go/internal/service"
)

const statusPollInterval = 2 * time.Second

// SSEHandler 提供任务推理事件的 SSE 实时流与断线补发。
type SSEHandler struct {
	svc    *service.TaskService
	stream *events.Stream
}

func NewSSEHandler(svc *service.TaskService, stream *events.Stream) *SSEHandler {
	return &SSEHandler{svc: svc, stream: stream}
}

func (h *SSEHandler) Events(c *gin.Context) {
	ctx := c.Request.Context()
	task, err := h.svc.GetTask(ctx, c.Param("id"))
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			c.JSON(http.StatusNotFound, gin.H{"error": "task not found"})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	flusher, ok := c.Writer.(http.Flusher)
	if !ok {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "streaming unsupported"})
		return
	}

	c.Header("Content-Type", "text/event-stream; charset=utf-8")
	c.Header("Cache-Control", "no-cache")
	c.Header("Connection", "keep-alive")
	c.Header("X-Accel-Buffering", "no")
	c.Writer.WriteHeader(http.StatusOK)
	_, _ = fmt.Fprint(c.Writer, "retry: 3000\n\n")
	flusher.Flush()

	lastID := c.GetHeader("Last-Event-ID")
	if lastID == "" {
		lastID = c.Query("last_event_id")
	}

	send := func(ev events.Event) {
		if ev.ID != "" {
			_, _ = fmt.Fprintf(c.Writer, "id: %s\n", ev.ID)
		}
		_, _ = fmt.Fprintf(c.Writer, "event: %s\ndata: %s\n\n", ev.Type, ev.Data)
		flusher.Flush()
	}

	// 排空 lastID 之后的所有历史事件
	drainHistory := func() bool {
		for {
			if ctx.Err() != nil {
				return false
			}
			more, err := h.stream.History(ctx, task.ID, lastID, 200)
			if err != nil {
				slog.Warn("读取任务历史事件失败", "task_id", task.ID, "error", err)
				return false
			}
			if len(more) == 0 {
				return true
			}
			for _, ev := range more {
				send(ev)
				lastID = ev.ID
			}
			if len(more) < 200 {
				return true
			}
		}
	}
	sendDone := func(status model.TaskStatus) {
		send(events.Event{Type: "done", Data: fmt.Sprintf(`{"status":%q}`, status)})
	}

	// 1. 先补发 Last-Event-ID 之后的历史事件（初始连接时从头补发）
	if !drainHistory() {
		return
	}

	// 补发完成后若任务已处于终态，直接结束，避免历史回放无谓等待
	if cur, err := h.svc.GetTask(ctx, strconv.FormatUint(task.ID, 10)); err == nil && cur.Status.IsTerminal() {
		if drainHistory() {
			sendDone(cur.Status)
		}
		return
	}
	if ctx.Err() != nil {
		return
	}

	lastBeat := time.Now()
	lastStatusCheck := time.Now()

	// 2. 无缝切换实时通道，直到任务进入终态
	for {
		if ctx.Err() != nil {
			return
		}
		evs, err := h.stream.Wait(ctx, task.ID, lastID, time.Second)
		if err != nil {
			slog.Warn("订阅任务实时事件失败", "task_id", task.ID, "error", err)
			return
		}
		if ctx.Err() != nil {
			return
		}

		terminalStatus := model.TaskStatus("")
		for _, ev := range evs {
			send(ev)
			lastID = ev.ID
			if st, ok := terminalStatusFromEvent(ev); ok {
				terminalStatus = st
			}
		}
		if terminalStatus != "" {
			if drainHistory() {
				sendDone(terminalStatus)
			}
			return
		}
		if len(evs) > 0 {
			continue
		}

		// 无新事件：发送心跳
		if time.Since(lastBeat) >= 15*time.Second {
			_, _ = fmt.Fprint(c.Writer, ": keep-alive\n\n")
			flusher.Flush()
			lastBeat = time.Now()
		}

		// 降低数据库轮询压力：每 2s 兜底检查一次任务状态（如 SUPERSEDED 无 status 事件）
		if time.Since(lastStatusCheck) < statusPollInterval {
			continue
		}
		lastStatusCheck = time.Now()
		cur, err := h.svc.GetTask(ctx, strconv.FormatUint(task.ID, 10))
		if err != nil {
			continue
		}
		if cur.Status.IsTerminal() {
			if drainHistory() {
				sendDone(cur.Status)
			}
			return
		}
	}
}

func terminalStatusFromEvent(ev events.Event) (model.TaskStatus, bool) {
	if ev.Type != "status" {
		return "", false
	}
	var payload struct {
		Status string `json:"status"`
	}
	if err := json.Unmarshal([]byte(ev.Data), &payload); err != nil {
		return "", false
	}
	st := model.TaskStatus(payload.Status)
	if st.IsTerminal() {
		return st, true
	}
	return "", false
}
