.PHONY: proto run-infra run-go run-py test-go test-py test build-go bench

# 重新生成 Go 与 Python gRPC / Protobuf 代码
proto:
	PATH="$$(go env GOPATH)/bin:$$PATH" protoc -I proto \
		--go_out=backend-go/api/gen --go_opt=module=github.com/xiaoxiaoniu1/OmniDesk/backend-go/api/gen \
		--go-grpc_out=backend-go/api/gen --go-grpc_opt=module=github.com/xiaoxiaoniu1/OmniDesk/backend-go/api/gen \
		proto/omnidesk/ai/v1/ai_engine.proto proto/omnidesk/tool/v1/business_tool.proto
	cd ai-python && uv run python -m grpc_tools.protoc -I ../proto \
		--python_out=app/proto_gen --grpc_python_out=app/proto_gen \
		../proto/omnidesk/ai/v1/ai_engine.proto ../proto/omnidesk/tool/v1/business_tool.proto

# 启动本地基础中间件（MySQL + Redis + PGVector + Kafka）
run-infra:
	cd devops && docker compose up -d mysql redis pgvector kafka

# 启动 Go 核心后端（HTTP :8091 / WebSocket :8092 / Tool gRPC :50052）
run-go:
	cd backend-go && go run ./cmd/server

# 启动 Python AI 编排与检索评测引擎（gRPC :50051）
run-py:
	cd ai-python && uv run python -m app.main

# 编译 Go 服务端二进制
build-go:
	cd backend-go && mkdir -p bin && go build -o bin/omnidesk-server ./cmd/server

# 运行 Go 单元测试（开启竞态检测）
test-go:
	cd backend-go && go test -v -race ./...

# 运行 Python AI 引擎单元测试
test-py:
	cd ai-python && uv run python -m pytest -v

# 全栈后端测试一键回归
test: test-go test-py

# 一键复现新 Go + Python 架构的性能压测与离线检索/FAQ 盲测评测指标
bench:
	cd backend-go && go test -v -run TestRealFeishuCorpusEvalAndBench ./internal/service/faq/...
	cd backend-go && go test -v -run TestWebSocketAndOutboxEndToEndLatencyBenchmark ./internal/app/...
	cd ai-python && uv run python -m pytest -v -s tests/test_live_eval_benchmark.py
