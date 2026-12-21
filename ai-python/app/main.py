"""Async gRPC server entrypoint for OmniDesk Python AI Engine (`:50051`)."""
from __future__ import annotations

import asyncio
import logging
import os
import signal
from contextlib import AsyncExitStack
from dataclasses import dataclass

import grpc

from app import proto_gen as _proto_gen  # noqa: F401
from app.agent.context_compactor import ContextCompactor
from app.agent.graph import AgentOrchestrator
from app.agent.intent import IntentClassifier
from app.clients.bge_models import BgeModelsClient
from app.clients.go_tools import GoToolsClient
from app.clients.llm import LLMClient
from app.config import AppConfig, load_config
from app.eval.ragas_runner import RagasRunner
from app.grpc_servicer import AiEngineServicer
from app.rag.kodo_sync import KodoSyncManager
from app.rag.pgvector_store import PgVectorStore
from app.rag.retriever import KnowledgeRetriever
from omnidesk.ai.v1 import ai_engine_pb2_grpc

logger = logging.getLogger("omnidesk.main")


@dataclass(slots=True)
class EngineBundle:
    """Container holding all wired runtime services for clean startup & graceful shutdown."""

    config: AppConfig
    bge_client: BgeModelsClient
    llm_client: LLMClient
    go_tools: GoToolsClient
    kodo_sync: KodoSyncManager
    pg_store: PgVectorStore
    retriever: KnowledgeRetriever
    intent_classifier: IntentClassifier
    context_compactor: ContextCompactor
    orchestrator: AgentOrchestrator
    ragas_runner: RagasRunner
    servicer: AiEngineServicer

    async def close(self) -> None:
        # Drain the indexer before closing any pool it may still be using.
        async with AsyncExitStack() as stack:
            for client in (self.bge_client, self.llm_client, self.go_tools, self.pg_store):
                stack.push_async_callback(client.close)
            await self.servicer._stop_refresh()


def build_engine_bundle(config: AppConfig | None = None) -> EngineBundle:
    """Wire all AI Engine components from `AppConfig`."""
    cfg = config or load_config()
    bge_client = BgeModelsClient(cfg)
    llm_client = LLMClient(cfg)
    go_tools = GoToolsClient(cfg.go_tool_grpc_addr, default_timeout=cfg.agent_tool_timeout_seconds)
    kodo_sync = KodoSyncManager(cfg)
    pg_store = PgVectorStore(cfg)
    retriever = KnowledgeRetriever(cfg, bge_client=bge_client, pg_store=pg_store, llm_client=llm_client)
    intent_classifier = IntentClassifier(cfg, bge_client=bge_client, llm_client=llm_client)
    context_compactor = ContextCompactor(cfg, llm_client=llm_client)
    orchestrator = AgentOrchestrator(
        cfg,
        llm_client=llm_client,
        intent_classifier=intent_classifier,
        context_compactor=context_compactor,
        retriever=retriever,
        go_tools=go_tools,
    )
    ragas_runner = RagasRunner(cfg)
    servicer = AiEngineServicer(
        config=cfg,
        bge_client=bge_client,
        llm_client=llm_client,
        kodo_sync=kodo_sync,
        pg_store=pg_store,
        retriever=retriever,
        orchestrator=orchestrator,
        ragas_runner=ragas_runner,
    )
    return EngineBundle(
        config=cfg,
        bge_client=bge_client,
        llm_client=llm_client,
        go_tools=go_tools,
        kodo_sync=kodo_sync,
        pg_store=pg_store,
        retriever=retriever,
        intent_classifier=intent_classifier,
        context_compactor=context_compactor,
        orchestrator=orchestrator,
        ragas_runner=ragas_runner,
        servicer=servicer,
    )


async def serve(config: AppConfig | None = None) -> None:
    """Start `grpc.aio.server()` and block until SIGINT/SIGTERM triggers graceful shutdown."""
    async with AsyncExitStack() as stack:
        bundle = build_engine_bundle(config)
        stack.push_async_callback(bundle.close)
        server = grpc.aio.server(options=[
            ("grpc.max_send_message_length", 32 * 1024 * 1024),
            ("grpc.max_receive_message_length", 32 * 1024 * 1024),
        ])
        stack.push_async_callback(server.stop, grace=5.0)
        ai_engine_pb2_grpc.add_AiEngineServiceServicer_to_server(bundle.servicer, server)
        bind_addr = f"{bundle.config.ai_grpc_host}:{bundle.config.ai_grpc_port}"
        port = server.add_insecure_port(bind_addr)
        if not port:
            raise RuntimeError(f"Failed to bind gRPC server on {bind_addr}")

        stop = asyncio.Event()
        loop = asyncio.get_running_loop()
        for sig in (signal.SIGINT, signal.SIGTERM):
            try:
                loop.add_signal_handler(sig, stop.set)
            except (NotImplementedError, RuntimeError):
                # Embedders without signal support can cancel the serve task.
                continue
            stack.callback(loop.remove_signal_handler, sig)
        await server.start()
        logger.info("AI Engine listening on port %d", port)
        await stop.wait()
    logger.info("AI Engine shutdown complete")


def main() -> None:
    logging.basicConfig(
        level=os.getenv("AI_LOG_LEVEL", "INFO").upper(),
        format="%(asctime)s %(levelname)s %(name)s - %(message)s",
    )
    # Request URLs can include signed object-store credentials.
    logging.getLogger("httpx").setLevel(logging.WARNING)
    logging.getLogger("httpcore").setLevel(logging.WARNING)
    asyncio.run(serve())


if __name__ == "__main__":
    main()
