from __future__ import annotations

import threading
import time
import os
import shutil
from concurrent.futures import ThreadPoolExecutor
from pathlib import Path
from urllib.parse import urlsplit

import requests
from requests.adapters import HTTPAdapter


class Fetcher:
    def __init__(self, interval: float = 0.2, timeout: int = 30):
        self.interval = interval
        self.timeout = timeout
        self._lock = threading.Lock()
        self._last: dict[str, float] = {}
        self._local = threading.local()
        self.assets_pool = ThreadPoolExecutor(max_workers=16)
        self._resource_lock = threading.Lock()
        self._resource_locks = {}
        self._resource_paths = {}

    def download_asset(self, url: str, target: Path) -> None:
        with self._resource_lock:
            lock = self._resource_locks.setdefault(url, threading.Lock())
        with lock:
            if target.is_file():
                self._resource_paths[url] = target
                return
            target.parent.mkdir(parents=True, exist_ok=True)
            cached = self._resource_paths.get(url)
            if cached and cached.is_file():
                try:
                    os.link(cached, target)
                except OSError:
                    shutil.copyfile(cached, target)
                return
            if shutil.disk_usage(target.parent).free < 2 * 1024**3:
                raise ValueError("Insufficient disk space; retain 2 GiB for remaining documents")
            response = self.get(url)
            if not response.content:
                raise ValueError("Empty asset")
            temporary = target.with_suffix(target.suffix + ".download")
            temporary.write_bytes(response.content)
            temporary.replace(target)
            self._resource_paths[url] = target

    def _session(self) -> requests.Session:
        if not hasattr(self._local, "session"):
            session = requests.Session()
            session.headers.update({
                "User-Agent": "FeishuHelpArchive/0.1 (personal research; contact via source site)",
                "Accept-Language": "zh-CN,zh;q=0.9,en-US;q=0.8,en;q=0.7",
            })
            session.mount("https://", HTTPAdapter(pool_connections=20, pool_maxsize=20))
            self._local.session = session
        return self._local.session

    def get(self, url: str) -> requests.Response:
        host = urlsplit(url).netloc
        last_error: Exception | None = None
        for attempt in range(5):
            with self._lock:
                wait = self.interval - (time.monotonic() - self._last.get(host, 0.0))
                if wait > 0:
                    time.sleep(wait)
                self._last[host] = time.monotonic()
            try:
                response = self._session().get(url, timeout=self.timeout)
                if response.status_code in (429, 500, 502, 503, 504):
                    last_error = RuntimeError(f"HTTP {response.status_code}")
                    retry_after = response.headers.get("Retry-After")
                    delay = float(retry_after) if retry_after and retry_after.isdigit() else min(30, 2 ** attempt)
                    time.sleep(delay)
                    continue
                response.raise_for_status()
                return response
            except requests.HTTPError as error:
                raise RuntimeError(f"HTTP {error.response.status_code} for {url}") from error
            except requests.RequestException as error:
                last_error = error
                time.sleep(min(30, 2 ** attempt))
        raise RuntimeError(f"Unable to fetch {url}: {last_error}")
