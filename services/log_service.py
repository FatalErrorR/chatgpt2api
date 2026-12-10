from __future__ import annotations

import hashlib
import json
import itertools
import os
import threading
import time
from dataclasses import dataclass, field
from datetime import date, datetime, timedelta, timezone
from pathlib import Path
from typing import Any, Iterator
from uuid import uuid4

from fastapi import HTTPException
from fastapi.concurrency import run_in_threadpool
from fastapi.responses import JSONResponse, StreamingResponse

from services.config import DATA_DIR
from services.protocol.error_response import anthropic_error_response, openai_error_response
from utils.helper import anthropic_sse_stream, sse_json_stream

LOG_TYPE_CALL = "call"
LOG_TYPE_ACCOUNT = "account"
INTERNAL_RESPONSE_KEYS = {"_account_email", "_conversation_id"}
# 日志页一次最多返回多少条（从最新的往前数）
LOG_LIST_LIMIT = 200
# 「只看错误」认的状态：调用失败，账号被标记异常、操作失败；另外带 error 字段的也算
ERROR_STATUSES = frozenset({"failed", "异常", "失败"})
# 错误日志的原始行里一定有其中之一（字段名或带引号的状态值，和有没有空格无关）：
# 先按子串粗筛，绝大多数行不用 json 解析
_ERROR_MARKERS = ('"error"', *(f'"{status}"' for status in sorted(ERROR_STATUSES)))


def is_error_log(item: dict[str, Any]) -> bool:
    detail = item.get("detail")
    if not isinstance(detail, dict):
        return False
    return bool(detail.get("error")) or detail.get("status") in ERROR_STATUSES


def log_search_text(item: dict[str, Any]) -> str:
    """关键词搜索的范围：摘要和详情里的所有值（不含字段名），小写。"""
    parts = [str(item.get("summary") or "")]

    def walk(value: object) -> None:
        if isinstance(value, dict):
            for child in value.values():
                walk(child)
        elif isinstance(value, list):
            for child in value:
                walk(child)
        elif value is not None:
            parts.append(str(value))

    walk(item.get("detail"))
    return "\n".join(parts).lower()


class LogService:
    def __init__(self, path: Path):
        self.path = path
        self.path.parent.mkdir(parents=True, exist_ok=True)
        self._lock = threading.Lock()

    @staticmethod
    def _legacy_id(raw_line: str, line_number: int) -> str:
        payload = f"{line_number}:{raw_line}".encode("utf-8", errors="ignore")
        return hashlib.sha1(payload).hexdigest()[:24]

    def _parse_line(self, raw_line: str, line_number: int) -> dict[str, Any] | None:
        try:
            item = json.loads(raw_line)
        except Exception:
            return None
        if not isinstance(item, dict):
            return None
        parsed = dict(item)
        parsed["id"] = str(parsed.get("id") or self._legacy_id(raw_line, line_number))
        return parsed

    @staticmethod
    def _serialize_item(item: dict[str, Any]) -> str:
        return json.dumps(item, ensure_ascii=False, separators=(",", ":"))

    @staticmethod
    def _utc8_day(item: dict[str, Any]) -> str:
        """日志的日期按 UTC+8 算（time 存的是服务器本地时间），和前端显示、今日生图一致。"""
        occurred = _parse_server_local_time(item.get("time"), _server_tz())
        return occurred.strftime("%Y-%m-%d") if occurred else str(item.get("time") or "")[:10]

    @staticmethod
    def _matches_filters(
        item: dict[str, Any],
        *,
        type: str = "",
        start_date: str = "",
        end_date: str = "",
        errors_only: bool = False,
        keyword: str = "",
    ) -> bool:
        """keyword 要先转小写。"""
        day = LogService._utc8_day(item)
        if type and item.get("type") != type:
            return False
        if start_date and day < start_date:
            return False
        if end_date and day > end_date:
            return False
        if errors_only and not is_error_log(item):
            return False
        if keyword and keyword not in log_search_text(item):
            return False
        return True

    def add(self, type: str, summary: str = "", detail: dict[str, Any] | None = None, **data: Any) -> None:
        item = {
            "id": uuid4().hex,
            "time": datetime.now().strftime("%Y-%m-%d %H:%M:%S"),
            "type": type,
            "summary": summary,
            "detail": detail or data,
        }
        line = self._serialize_item(item) + "\n"
        with self._lock:
            with self.path.open("a", encoding="utf-8") as file:
                file.write(line)
            self._bump_daily_counts_locked(item)

    def list(
        self,
        type: str = "",
        start_date: str = "",
        end_date: str = "",
        limit: int = LOG_LIST_LIMIT,
        errors_only: bool = False,
        keyword: str = "",
    ) -> list[dict[str, Any]]:
        """Newest matching lines, read from the end of the file. Stops at `limit`.

        errors_only 只要错误（见 is_error_log）；keyword 不分大小写，搜摘要和详情里的值。
        日志有几百 MB：先在原始行上按子串粗筛，不可能命中的行不做 json 解析；
        时间也直接比原始字符串，粗筛跳过的行照样能在越过开始日期时停下。
        """
        if not self.path.exists() or limit <= 0:
            return []
        start_local = _utc8_day_start_as_server_local(start_date) if start_date else ""
        needle = keyword.strip().lower()
        # 值里的引号、反斜杠在原始行里是转义过的，粗筛按转义后的写法找
        raw_needle = json.dumps(needle, ensure_ascii=False)[1:-1]
        items: list[dict[str, Any]] = []
        for raw_line in self._reversed_lines():
            if start_local:
                occurred = _raw_time(raw_line)
                if occurred and occurred < start_local:
                    break
            if raw_needle and raw_needle not in raw_line.lower():
                continue
            if errors_only and not any(marker in raw_line for marker in _ERROR_MARKERS):
                continue
            item = self._parse_line(raw_line, 0)
            if item is None:
                continue
            if not self._matches_filters(
                item, type=type, start_date=start_date, end_date=end_date, errors_only=errors_only, keyword=needle
            ):
                continue
            items.append(item)
            if len(items) >= limit:
                break
        return items

    def _reversed_lines(self, chunk_size: int = 256 * 1024) -> Iterator[str]:
        with self.path.open("rb") as file:
            file.seek(0, os.SEEK_END)
            position = file.tell()
            pending = b""
            while position > 0:
                size = min(chunk_size, position)
                position -= size
                file.seek(position)
                pending = file.read(size) + pending
                parts = pending.split(b"\n")
                pending = parts[0]
                for part in reversed(parts[1:]):
                    if part:
                        yield part.decode("utf-8", "replace")
            if pending:
                yield pending.decode("utf-8", "replace")

    def _counts_path(self) -> Path:
        return self.path.with_name("image_output_counts.json")

    def image_output_counts(self, now: datetime | None = None) -> dict[str, dict[str, int]]:
        """Successful 文生图/图生图 counts in Beijing-time windows.

        Kept as daily totals beside the log. The 228MB log is scanned once to
        build that file; later calls only add the new line.
        """
        self._ensure_daily_counts()
        days = self._read_daily_counts()
        cst = timezone(timedelta(hours=8))
        moment = now.astimezone(cst) if now is not None else datetime.now(cst)
        today = moment.date()
        windows = {
            "today": (today, today),
            "yesterday": (today - timedelta(days=1), today - timedelta(days=1)),
            "d7": (today - timedelta(days=6), today),
            "d14": (today - timedelta(days=13), today),
            "d15": (today - timedelta(days=14), today),
            "d30": (today - timedelta(days=29), today),
            # 每日合计从不删除，「全部」就是有记录以来的总数
            "all": (date.min, today),
        }
        counts = {kind: {key: 0 for key in windows} for kind in ("edits", "generations")}
        for day_text, kinds in days.items():
            try:
                day = datetime.strptime(day_text, "%Y-%m-%d").date()
            except ValueError:
                continue
            if not isinstance(kinds, dict):
                continue
            for key, (start, end) in windows.items():
                if start <= day <= end:
                    for kind in ("edits", "generations"):
                        counts[kind][key] += int(kinds.get(kind) or 0)
        return counts

    def _ensure_daily_counts(self) -> None:
        with self._lock:
            if self._counts_path().exists():
                return
            self._write_daily_counts_locked(self._scan_daily_counts())

    def _read_daily_counts(self) -> dict[str, dict[str, int]]:
        try:
            data = json.loads(self._counts_path().read_text(encoding="utf-8"))
        except Exception:
            return {}
        days = data.get("days") if isinstance(data, dict) else None
        return days if isinstance(days, dict) else {}

    def _scan_daily_counts(self) -> dict[str, dict[str, int]]:
        days: dict[str, dict[str, int]] = {}
        if not self.path.exists():
            return days
        with self.path.open(encoding="utf-8") as file:
            for raw_line in file:
                counted = self._success_images(raw_line)
                if counted is None:
                    continue
                day, kind, count = counted
                bucket = days.setdefault(day, {"edits": 0, "generations": 0})
                bucket[kind] += count
        return days

    def _bump_daily_counts_locked(self, item: dict[str, Any]) -> None:
        path = self._counts_path()
        if not path.exists():
            return
        counted = self._success_images(item)
        if counted is None:
            return
        day, kind, count = counted
        days = self._read_daily_counts()
        bucket = days.setdefault(day, {"edits": 0, "generations": 0})
        bucket[kind] = int(bucket.get(kind) or 0) + count
        self._write_daily_counts_locked(days)

    def _write_daily_counts_locked(self, days: dict[str, dict[str, int]]) -> None:
        path = self._counts_path()
        temporary = path.with_suffix(".json.tmp")
        temporary.write_text(json.dumps({"days": days}, ensure_ascii=False, separators=(",", ":")), encoding="utf-8")
        os.replace(temporary, path)

    @staticmethod
    def _success_images(item: object) -> tuple[str, str, int] | None:
        if isinstance(item, str):
            if '"type":"call"' not in item or "/v1/images/" not in item:
                return None
            try:
                item = json.loads(item)
            except Exception:
                return None
        if not isinstance(item, dict) or item.get("type") != "call":
            return None
        detail = item.get("detail")
        if not isinstance(detail, dict) or detail.get("status") != "success":
            return None
        kind = {"/v1/images/edits": "edits", "/v1/images/generations": "generations"}.get(
            str(detail.get("endpoint") or "")
        )
        urls = detail.get("urls")
        count = len(urls) if isinstance(urls, list) else 0
        if kind is None or count <= 0:
            return None
        occurred = _parse_server_local_time(item.get("time"), _server_tz())
        if occurred is None:
            return None
        return occurred.strftime("%Y-%m-%d"), kind, count
    def delete(self, ids: list[str]) -> dict[str, int]:
        """Drop lines by id without stopping writers.

        The log is hundreds of MB. Lines are streamed into a temp file and only
        lines that could match are parsed. add() keeps appending meanwhile;
        whatever it wrote after the scan started is copied over under the lock
        just before the swap, so no new line is lost.
        """
        target_ids = {str(item or "").strip() for item in ids if str(item or "").strip()}
        if not self.path.exists() or not target_ids:
            return {"removed": 0}
        temporary = self.path.with_name(self.path.name + ".tmp")
        removed = 0
        try:
            with self.path.open("rb") as source, temporary.open("wb") as target:
                scanned = source.seek(0, os.SEEK_END)
                source.seek(0)
                for raw in iter(source.readline, b""):
                    if source.tell() > scanned or not raw.endswith(b"\n"):
                        # Written after the scan began (or still being written); the tail copy keeps it.
                        source.seek(source.tell() - len(raw))
                        break
                    if self._line_has_id(raw, target_ids):
                        removed += 1
                    else:
                        target.write(raw)
                scanned = source.tell()
                if removed == 0:
                    temporary.unlink()
                    return {"removed": 0}
                with self._lock:
                    source.seek(scanned)
                    for chunk in iter(lambda: source.read(1024 * 1024), b""):
                        target.write(chunk)
                    target.flush()
                    os.replace(temporary, self.path)
        finally:
            temporary.unlink(missing_ok=True)
        return {"removed": removed}

    def _line_has_id(self, raw: bytes, target_ids: set[str]) -> bool:
        text = raw.rstrip(b"\r\n").decode("utf-8", "replace")
        # add() writes the id first, so most lines are ruled out without json.loads.
        if text.startswith('{"id":') and not any(target in text for target in target_ids):
            return False
        # list() derives ids for legacy id-less lines with line number 0; match that.
        item = self._parse_line(text, 0)
        return item is not None and item["id"] in target_ids


def _server_tz():
    """日志 time 用的服务器本地时区（线上容器是 UTC）。"""
    return datetime.now().astimezone().tzinfo or timezone.utc


def _raw_time(raw_line: str) -> str:
    """原始行里的 time（服务器本地时间，"YYYY-MM-DD HH:MM:SS"），不解析整行；找不到返回空串。

    add() 把 id、time 写在最前面，第一个 "time": 就是它；值里的引号是转义过的，不会误中。"""
    index = raw_line.find('"time":')
    if index < 0:
        return ""
    quote = raw_line.find('"', index + 7)
    if quote < 0 or quote > index + 8:  # 冒号后最多一个空格
        return ""
    value = raw_line[quote + 1:quote + 20]
    return value if len(value) == 19 and value[4] == "-" and value[10] == " " and value[13] == ":" else ""


def _utc8_day_start_as_server_local(day: str) -> str:
    """UTC+8 的某天 0 点换成服务器本地时间的字符串，和日志的 time 直接比大小。认不出的日期返回空串。"""
    try:
        start = datetime.strptime(day[:10], "%Y-%m-%d").replace(tzinfo=timezone(timedelta(hours=8)))
    except ValueError:
        return ""
    return start.astimezone(_server_tz()).strftime("%Y-%m-%d %H:%M:%S")


def _parse_server_local_time(value: object, server_tz: datetime.tzinfo) -> datetime | None:
    text = str(value or "").strip()
    if len(text) < 19:
        return None
    try:
        parsed = datetime.strptime(text[:19], "%Y-%m-%d %H:%M:%S")
    except ValueError:
        return None
    return parsed.replace(tzinfo=server_tz).astimezone(timezone(timedelta(hours=8)))


log_service = LogService(DATA_DIR / "logs.jsonl")


def _collect_urls(value: object) -> list[str]:
    urls: list[str] = []
    if isinstance(value, dict):
        for key, item in value.items():
            if key == "url" and isinstance(item, str):
                urls.append(item)
            elif key == "urls" and isinstance(item, list):
                urls.extend(str(url) for url in item if isinstance(url, str))
            else:
                urls.extend(_collect_urls(item))
    elif isinstance(value, list):
        for item in value:
            urls.extend(_collect_urls(item))
    return urls


def _collect_account_emails(value: object) -> list[str]:
    emails: list[str] = []
    if isinstance(value, dict):
        for key, item in value.items():
            if key in {"_account_email", "account_email"} and isinstance(item, str) and item.strip():
                emails.append(item.strip())
            else:
                emails.extend(_collect_account_emails(item))
    elif isinstance(value, list):
        for item in value:
            emails.extend(_collect_account_emails(item))
    return emails


def _collect_conversation_ids(value: object) -> list[str]:
    ids: list[str] = []
    if isinstance(value, dict):
        for key, item in value.items():
            if key == "_conversation_id" and isinstance(item, str) and item.strip():
                ids.append(item.strip())
            else:
                ids.extend(_collect_conversation_ids(item))
    elif isinstance(value, list):
        for item in value:
            ids.extend(_collect_conversation_ids(item))
    return ids


def _strip_internal_response_fields(value: object) -> object:
    if isinstance(value, dict):
        return {
            key: _strip_internal_response_fields(item)
            for key, item in value.items()
            if key not in INTERNAL_RESPONSE_KEYS
        }
    if isinstance(value, list):
        return [_strip_internal_response_fields(item) for item in value]
    return value


def _request_excerpt(text: object, limit: int = 1000) -> str:
    value = str(text or "").strip()
    if not value:
        return ""
    normalized = " ".join(value.split())
    if len(normalized) <= limit:
        return normalized
    return normalized[: limit - 1].rstrip() + "…"


def _image_error_response(exc: Exception) -> JSONResponse:
    from services.protocol.conversation import public_image_error_message

    message = public_image_error_message(str(exc))
    if "no available image quota" in message.lower():
        return openai_error_response(
            {
                "error": {
                    "message": "no available image quota",
                    "type": "insufficient_quota",
                    "param": None,
                    "code": "insufficient_quota",
                }
            },
            429,
        )
    if hasattr(exc, "to_openai_error") and hasattr(exc, "status_code"):
        return JSONResponse(status_code=int(exc.status_code), content=exc.to_openai_error())
    return openai_error_response(message, 502)


def _protocol_error_response(exc: Exception, status_code: int, sse: str) -> JSONResponse:
    message = str(exc)
    if sse == "anthropic":
        return anthropic_error_response(message, status_code)
    return openai_error_response(message, status_code)


def _next_item(items):
    try:
        return True, next(items)
    except StopIteration:
        return False, None


@dataclass
class LoggedCall:
    identity: dict[str, object]
    endpoint: str
    model: str
    summary: str
    started: float = field(default_factory=time.time)
    request_text: str = ""
    request_shape: dict[str, int] | None = None
    size: str = ""

    async def run(self, handler, *args, sse: str = "openai"):
        from services.protocol.conversation import ImageGenerationError

        try:
            result = await run_in_threadpool(handler, *args)
        except ImageGenerationError as exc:
            self.log("调用失败", status="failed", error=str(exc), account_email=getattr(exc, "account_email", ""),
                     conversation_id=getattr(exc, "conversation_id", ""))
            return _image_error_response(exc)
        except HTTPException as exc:
            self.log("调用失败", status="failed", error=str(exc.detail))
            raise
        except Exception as exc:
            self.log("调用失败", status="failed", error=str(exc), account_email=getattr(exc, "account_email", ""))
            if self.endpoint.startswith("/v1/images"):
                return _image_error_response(exc)
            return _protocol_error_response(exc, 502, sse)

        if isinstance(result, dict):
            self.log("调用完成", result)
            response = dict(result)
            response.pop("_account_email", None)
            return response

        sender = anthropic_sse_stream if sse == "anthropic" else sse_json_stream
        try:
            has_first, first = await run_in_threadpool(_next_item, result)
        except ImageGenerationError as exc:
            self.log("调用失败", status="failed", error=str(exc), account_email=getattr(exc, "account_email", ""),
                     conversation_id=getattr(exc, "conversation_id", ""))
            return _image_error_response(exc)
        except HTTPException as exc:
            self.log("调用失败", status="failed", error=str(exc.detail))
            raise
        except Exception as exc:
            self.log("调用失败", status="failed", error=str(exc), account_email=getattr(exc, "account_email", ""))
            if self.endpoint.startswith("/v1/images"):
                return _image_error_response(exc)
            return _protocol_error_response(exc, 502, sse)
        if not has_first:
            self.log("流式调用结束")
            return StreamingResponse(sender(()), media_type="text/event-stream")
        return StreamingResponse(sender(self.stream(itertools.chain([first], result))), media_type="text/event-stream")

    def stream(self, items):
        urls: list[str] = []
        account_emails: list[str] = []
        conversation_ids: list[str] = []
        failed = False
        try:
            for item in items:
                urls.extend(_collect_urls(item))
                account_emails.extend(_collect_account_emails(item))
                conversation_ids.extend(_collect_conversation_ids(item))
                yield _strip_internal_response_fields(item)
        except Exception as exc:
            failed = True
            self.log(
                "流式调用失败",
                status="failed",
                error=str(exc),
                urls=urls,
                account_email=(account_emails[0] if account_emails else getattr(exc, "account_email", "")),
                conversation_id=(conversation_ids[0] if conversation_ids else getattr(exc, "conversation_id", "")),
            )
            if self.endpoint.startswith("/v1/images") and not hasattr(exc, "to_openai_error"):
                from services.protocol.conversation import ImageGenerationError, public_image_error_message

                raise ImageGenerationError(public_image_error_message(str(exc))) from exc
            raise
        finally:
            if not failed:
                self.log("流式调用结束", urls=urls, account_email=account_emails[0] if account_emails else "",
                         conversation_id=conversation_ids[0] if conversation_ids else "")

    def log(self, suffix: str, result: object = None, status: str = "success", error: str = "",
            urls: list[str] | None = None, account_email: str = "", conversation_id: str = "") -> None:
        detail = {
            "key_id": self.identity.get("id"),
            "key_name": self.identity.get("name"),
            "role": self.identity.get("role"),
            "endpoint": self.endpoint,
            "model": self.model,
            "started_at": datetime.fromtimestamp(self.started).strftime("%Y-%m-%d %H:%M:%S"),
            "ended_at": datetime.now().strftime("%Y-%m-%d %H:%M:%S"),
            "duration_ms": int((time.time() - self.started) * 1000),
            "status": status,
        }
        request_excerpt = _request_excerpt(self.request_text)
        if request_excerpt:
            detail["request_text"] = request_excerpt
        if self.request_shape:
            detail["request_shape"] = self.request_shape
        if str(self.size or "").strip():
            detail["size"] = str(self.size).strip()
        if error:
            detail["error"] = error
        email = str(account_email or "").strip()
        if not email:
            emails = _collect_account_emails(result)
            email = emails[0] if emails else ""
        if email:
            detail["account_email"] = email
        conv_id = str(conversation_id or "").strip()
        if not conv_id:
            conv_ids = _collect_conversation_ids(result)
            conv_id = conv_ids[0] if conv_ids else ""
        if conv_id:
            detail["conversation_id"] = conv_id
        collected_urls = [*(urls or []), *_collect_urls(result)]
        if collected_urls and not self.endpoint.startswith("/v1/search"):
            detail["urls"] = list(dict.fromkeys(collected_urls))
        log_service.add(LOG_TYPE_CALL, f"{self.summary}{suffix}", detail)
