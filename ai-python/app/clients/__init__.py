"""Shared ownership rules for per-event-loop client resources."""
from __future__ import annotations

import asyncio
from collections.abc import Awaitable, Callable
from typing import Generic, TypeVar

_T = TypeVar("_T")


class _LazyResource(Generic[_T]):
    """Create once, and never reopen after shutdown. The lock never spans requests."""

    def __init__(self, create: Callable[[], _T], close: Callable[[_T], Awaitable[None]]) -> None:
        self._create = create
        self._close = close
        self._value: _T | None = None
        self._closed = False
        self._lock = asyncio.Lock()

    async def get(self) -> _T:
        async with self._lock:
            if self._closed:
                raise RuntimeError("Client already closed")
            if self._value is None:
                self._value = self._create()
            return self._value

    async def close(self) -> None:
        async with self._lock:
            self._closed = True
            if self._value is not None:
                await self._close(self._value)
                self._value = None
