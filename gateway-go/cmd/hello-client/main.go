// M0.3 最小链路验证：Go gRPC Client（Server Streaming + context 取消）。
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	reviewerv1 "github.com/bobkiki/pr-review-agent/gateway-go/gen/reviewer/v1"
)

func main() {
	addr := flag.String("addr", "localhost:50051", "Python Agent gRPC 地址")
	cancelAfter := flag.Int("cancel-after", 0, "收到 N 条事件后主动取消（0 表示不取消）")
	timeout := flag.Duration("timeout", 30*time.Second, "整体超时时间")
	flag.Parse()

	conn, err := grpc.NewClient(*addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		log.Fatalf("创建连接失败: %v", err)
	}
	defer conn.Close()

	client := reviewerv1.NewReviewerClient(conn)

	ctx, cancel := context.WithTimeout(context.Background(), *timeout)
	defer cancel()

	req := &reviewerv1.StartReviewRequest{
		RepoFullName:  "bobkiki/pr-review-agent",
		PrNumber:      1,
		HeadSha:       "deadbeef",
		BaseSha:       "cafebabe",
		DiffPath:      "/tmp/mock.diff",
		WorkspacePath: "/tmp/mock-workspace",
		Model:         "deepseek-chat",
	}

	stream, err := client.StartReview(ctx, req)
	if err != nil {
		log.Fatalf("StartReview 失败: %v", err)
	}

	received := 0
	for {
		event, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			if ctx.Err() != nil {
				fmt.Printf("已主动取消，停止接收（已收到 %d 条事件）：%v\n", received, ctx.Err())
				break
			}
			log.Fatalf("Recv 失败: %v", err)
		}
		received++
		fmt.Printf("事件 #%d id=%s type=%s\n", received, event.GetEventId(), payloadType(event))
		if *cancelAfter > 0 && received >= *cancelAfter {
			fmt.Printf("收到 %d 条事件后主动调用 cancel()\n", received)
			cancel()
			break
		}
	}

	fmt.Printf("完成：共收到 %d 条事件\n", received)
}

func payloadType(e *reviewerv1.ReviewEvent) string {
	switch p := e.GetPayload().(type) {
	case *reviewerv1.ReviewEvent_Thinking:
		return "thinking(" + p.Thinking.GetStage() + ")"
	case *reviewerv1.ReviewEvent_ToolCall:
		return "tool_call(" + p.ToolCall.GetToolName() + ")"
	case *reviewerv1.ReviewEvent_ToolResult:
		return "tool_result(" + p.ToolResult.GetToolName() + ")"
	case *reviewerv1.ReviewEvent_FinalReview:
		return fmt.Sprintf("final_review(lgtm=%v, findings=%d)", p.FinalReview.GetLgtm(), len(p.FinalReview.GetFindings()))
	case *reviewerv1.ReviewEvent_TokenUsage:
		return "token_usage"
	case *reviewerv1.ReviewEvent_Error:
		return "error(" + p.Error.GetCode() + ")"
	default:
		return "unknown"
	}
}
