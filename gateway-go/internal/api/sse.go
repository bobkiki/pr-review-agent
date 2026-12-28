package api

import (
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"github.com/bobkiki/pr-review-agent/gateway-go/internal/events"
	"github.com/bobkiki/pr-review-agent/gateway-go/internal/service"
)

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

	// 1. 先补发 Last-Event-ID 之后的历史事件（初始连接时从头补发）
	for {
		if ctx.Err() != nil {
			return
		}
		hist, err := h.stream.History(ctx, task.ID, lastID, 200)
		if err != nil {
			slog.Warn("读取任务历史事件失败", "task_id", task.ID, "error", err)
			return
		}
		if len(hist) == 0 {
			break
		}
		for _, ev := range hist {
			send(ev)
			lastID = ev.ID
		}
		if len(hist) < 200 {
			break
		}
	}

	lastBeat := time.Now()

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
		for _, ev := range evs {
			send(ev)
			lastID = ev.ID
		}
		if len(evs) > 0 {
			continue
		}

		// 无新事件：发送心跳并检查任务是否已进入终态
		if time.Since(lastBeat) >= 15*time.Second {
			_, _ = fmt.Fprint(c.Writer, ": keep-alive\n\n")
			flusher.Flush()
			lastBeat = time.Now()
		}

		cur, err := h.svc.GetTask(ctx, strconv.FormatUint(task.ID, 10))
		if err != nil {
			continue
		}
		if cur.Status.IsTerminal() {
			// 结束前再排空一次，避免终态前最后写入的事件丢失
			for {
				more, err := h.stream.History(ctx, task.ID, lastID, 200)
				if err != nil || len(more) == 0 {
					break
				}
				for _, ev := range more {
					send(ev)
					lastID = ev.ID
				}
				if len(more) < 200 {
					break
				}
			}
			send(events.Event{Type: "done", Data: fmt.Sprintf(`{"status":%q}`, cur.Status)})
			return
		}
	}
}
