"""代理清单：给账号上的代理地址起名字、记录健康状况，导入时把新账号平均分到选中的代理。

账号仍然只认自己的 proxy 字符串，这份清单不参与选出口。健康状况只放内存，重启清零。
"""

from __future__ import annotations

import json
import re
import time
from collections.abc import Callable
from pathlib import Path
from urllib.parse import urlsplit
from threading import Lock

from services.config import DATA_DIR
from services.proxy_service import normalize_proxy_url

# 连续这么多次请求失败（重试后仍是 Cloudflare 挑战页，或连接出错）就标记异常；成功一次即恢复
FAILURE_THRESHOLD = 3
MAX_BATCH_LINES = 500
PROXY_SCHEMES = {"http", "https", "socks", "socks4", "socks4a", "socks5", "socks5h"}
# 这些状态的账号不再发请求，不占代理名额：分配新账号、迁移账号和「单代理最多账号数」只算其余账号
IDLE_ACCOUNT_STATUSES = frozenset({"异常", "禁用"})


def occupies_proxy_slot(account: dict) -> bool:
    return account.get("status") not in IDLE_ACCOUNT_STATUSES


def mask_proxy_url(url: str) -> str:
    """隐藏代理密码：scheme://user:pass@host:port -> scheme://user:***@host:port。

    host:port:user:pass 这种写法先按实际请求的方式转成 URL 再隐藏。"""
    if "://" not in url:
        url = normalize_proxy_url(url)
    if "@" not in url:
        return url
    credentials, host = url.rsplit("@", 1)
    scheme, sep, userinfo = credentials.rpartition("://")
    user = userinfo.split(":", 1)[0]
    return f"{scheme}{sep}{user}:***@{host}"


def proxy_key(url: str) -> str:
    """同一代理不同写法的统一识别值：与实际请求一样归一化（socks5 -> socks5h、host:port 补 http），
    scheme 和主机名不分大小写，去掉末尾斜杠。只用于比对，不写回账号。"""
    url = normalize_proxy_url(url).rstrip("/")
    scheme, sep, rest = url.partition("://")
    if not sep:
        return url
    userinfo, at, host = rest.rpartition("@")
    return f"{scheme.lower()}://{userinfo}{at}{host.lower()}"


def parse_proxy_line(line: str) -> str:
    """把一行代理转成要保存的地址；格式不对抛 ValueError。

    host:port:user:pass 和 host:port 转成 http:// 地址（账号密码做 URL 编码）；带 scheme 的地址原样保留。
    """
    line = line.strip()
    url = line if "://" in line else normalize_proxy_url(line)
    if "://" not in url:
        raise ValueError("格式应为 host:port:账号:密码、host:port 或完整代理地址")
    parts = urlsplit(url)
    if parts.scheme.lower() not in PROXY_SCHEMES:
        raise ValueError(f"不支持的代理协议 {parts.scheme}")
    try:
        port = parts.port
    except ValueError:
        port = None
    if not parts.hostname or not port:
        raise ValueError("缺少主机或端口不正确")
    return url


def _next_vendor_number(names: list[str], vendor: str) -> int:
    """厂商已有的最大序号 + 1。认「厂商-3」「厂商 3」「厂商3」等写法，厂商名不分大小写。"""
    pattern = re.compile(rf"^{re.escape(vendor)}\s*[-_#]?\s*(\d+)$", re.IGNORECASE)
    numbers = [int(match.group(1)) for name in names if (match := pattern.match(name.strip()))]
    return max(numbers, default=0) + 1


class CapacityError(ValueError):
    """代理名额不够：shortfall 是还差几个位置。"""

    def __init__(self, shortfall: int, max_per_proxy: int):
        super().__init__(f"代理名额不足：还差 {shortfall} 个位置。先添加代理，或在设置里调大「单代理最多账号数」（现在是 {max_per_proxy}）")
        self.shortfall = shortfall


def pick_least_loaded(options: list[str], loads: dict[str, int], count: int, max_per_proxy: int | None = None) -> list[str]:
    """把 count 个账号依次给当前负载最少的代理（并列按 options 顺序），每个代理不超过 max_per_proxy。
    loads 按 options 里的写法给出当前负载，不会被修改。名额不够时抛 CapacityError，不做部分分配。"""
    current = {url: loads.get(url, 0) for url in options}
    picks: list[str] = []
    for _ in range(count):
        room = [url for url in options if max_per_proxy is None or current[url] < max_per_proxy]
        if not room:
            raise CapacityError(count - len(picks), max_per_proxy or 0)
        pick = min(room, key=current.__getitem__)
        current[pick] += 1
        picks.append(pick)
    return picks


def _counts_by_key(account_counts: dict[str, int]) -> dict[str, int]:
    counts: dict[str, int] = {}
    for url, count in account_counts.items():
        if url:
            counts[proxy_key(url)] = counts.get(proxy_key(url), 0) + int(count)
    return counts


class ProxyList:
    def __init__(self, store_file: Path):
        self._store_file = store_file
        self._lock = Lock()
        self._entries: list[dict] = self._load()
        self._health: dict[str, dict] = {}  # 按 proxy_key
        self._reserved: dict[str, int] = {}  # 已分配、账号还没入库（协议登录进行中）的数量，按 proxy_key

    def _load(self) -> list[dict]:
        try:
            raw = json.loads(self._store_file.read_text(encoding="utf-8"))
        except (OSError, ValueError):
            return []
        entries: dict[str, dict] = {}
        for item in raw if isinstance(raw, list) else []:
            url = str(item.get("url") or "").strip() if isinstance(item, dict) else ""
            if url:
                entry: dict = {"url": url, "name": str(item.get("name") or "").strip()}
                if item.get("disabled") is True:
                    entry["disabled"] = True
                entries.setdefault(proxy_key(url), entry)
        return list(entries.values())

    def _save_locked(self) -> None:
        self._store_file.parent.mkdir(parents=True, exist_ok=True)
        self._store_file.write_text(json.dumps(self._entries, ensure_ascii=False, indent=2) + "\n", encoding="utf-8")

    def _find_locked(self, url: str) -> dict | None:
        key = proxy_key(url)
        return next((entry for entry in self._entries if proxy_key(entry["url"]) == key), None)

    # ── 清单 ──────────────────────────────────────────────
    def list_entries(self, account_counts: dict[str, int], active_counts: dict[str, int] | None = None) -> list[dict]:
        """返回清单；账号上用到但清单里没有的代理自动补进来（名字留空）。

        account_count 是代理上的全部账号，active_account_count 只算占名额的（不含异常、禁用），
        没给 active_counts 时两者相同。"""
        counts = _counts_by_key(account_counts)
        active = counts if active_counts is None else _counts_by_key(active_counts)
        with self._lock:
            missing = [url for url in account_counts if url and self._find_locked(url) is None]
            for url in missing:
                if self._find_locked(url) is None:  # 同一代理的多种写法只补一条
                    self._entries.append({"url": url, "name": ""})
            if missing:
                self._save_locked()
            return [
                {
                    **entry,
                    "disabled": bool(entry.get("disabled")),
                    "key": proxy_key(entry["url"]),
                    "masked_url": mask_proxy_url(entry["url"]),
                    "account_count": counts.get(proxy_key(entry["url"]), 0),
                    "active_account_count": active.get(proxy_key(entry["url"]), 0),
                    "health": self._health_view_locked(entry["url"]),
                }
                for entry in self._entries
            ]

    def add(self, url: str, name: str = "") -> None:
        url = url.strip()
        if not url:
            raise ValueError("请填写代理地址")
        with self._lock:
            if self._find_locked(url) is not None:
                raise ValueError("这个代理已经在清单里")
            self._entries.append({"url": url, "name": name.strip()})
            self._save_locked()

    def add_batch(self, text: str, vendor: str = "") -> dict:
        """批量添加，每行一个代理。填了厂商时依次命名「厂商-N」，N 从这个厂商已有的最大序号往后接；
        已在清单里（含同一代理的其它写法）或本批重复的跳过，不占序号；格式不对的行列出来。"""
        vendor = vendor.strip()
        lines = [(number, line.strip()) for number, line in enumerate(text.splitlines(), 1) if line.strip()]
        if not lines:
            raise ValueError("请填写代理，每行一个")
        if len(lines) > MAX_BATCH_LINES:
            raise ValueError(f"一次最多 {MAX_BATCH_LINES} 个代理")
        added: list[dict] = []
        skipped: list[dict] = []
        invalid: list[dict] = []
        with self._lock:
            sequence = _next_vendor_number([entry["name"] for entry in self._entries], vendor) if vendor else 0
            for number, line in lines:
                try:
                    url = parse_proxy_line(line)
                except ValueError as exc:
                    invalid.append({"line": number, "text": mask_proxy_url(line), "error": str(exc)})
                    continue
                existing = self._find_locked(url)
                if existing is not None:
                    reason = "本批重复" if any(item is existing for item in added) else "已在清单里"
                    skipped.append({"line": number, "text": mask_proxy_url(line), "reason": reason, "name": existing["name"]})
                    continue
                entry = {"url": url, "name": f"{vendor}-{sequence}" if vendor else ""}
                sequence += 1
                self._entries.append(entry)
                added.append(entry)
            if added:
                self._save_locked()
        return {
            "added": [{"name": entry["name"], "masked_url": mask_proxy_url(entry["url"]), "key": proxy_key(entry["url"])} for entry in added],
            "skipped": skipped,
            "invalid": invalid,
        }

    def rename(self, url: str, name: str) -> None:
        with self._lock:
            entry = self._find_locked(url.strip())
            if entry is None:
                raise ValueError("代理不存在")
            entry["name"] = name.strip()
            self._save_locked()

    def delete(self, url: str, account_counts: dict[str, int]) -> None:
        account_count = _counts_by_key(account_counts).get(proxy_key(url), 0)
        if account_count > 0:
            raise ValueError(f"还有 {account_count} 个账号在用这个代理，先把它们改到别的代理")
        with self._lock:
            entry = self._find_locked(url.strip())
            if entry is None:
                raise ValueError("代理不存在")
            self._entries.remove(entry)
            self._health.pop(proxy_key(entry["url"]), None)
            self._save_locked()

    # ── 停用 ──────────────────────────────────────────────
    def set_disabled(self, urls: list[str], disabled: bool) -> int:
        """停用 / 启用代理（按同一代理的识别值匹配）。停用的代理不再参与任何分配；账号要先迁走。返回改动条数。"""
        keys = {proxy_key(url) for url in urls if url.strip()}
        changed = 0
        with self._lock:
            for entry in self._entries:
                if proxy_key(entry["url"]) not in keys or bool(entry.get("disabled")) == disabled:
                    continue
                if disabled:
                    entry["disabled"] = True
                else:
                    entry.pop("disabled", None)
                changed += 1
            if changed:
                self._save_locked()
        return changed

    def is_disabled(self, url: str) -> bool:
        with self._lock:
            entry = self._find_locked(url)
            return bool(entry and entry.get("disabled"))

    def reserved_counts(self) -> dict[str, int]:
        """其它批次（协议登录进行中）预留的名额，按 proxy_key。"""
        with self._lock:
            return dict(self._reserved)

    # ── 健康 ──────────────────────────────────────────────
    def record_success(self, url: str) -> None:
        if not url:
            return
        with self._lock:
            health = self._health.setdefault(proxy_key(url), {})
            health["successes"] = health.get("successes", 0) + 1
            health["consecutive_failures"] = 0
            health["last_success_at"] = time.time()

    def record_failure(self, url: str, error: str) -> None:
        if not url:
            return
        with self._lock:
            health = self._health.setdefault(proxy_key(url), {})
            health["failures"] = health.get("failures", 0) + 1
            health["consecutive_failures"] = health.get("consecutive_failures", 0) + 1
            health["last_error"] = error[:300]
            health["last_failure_at"] = time.time()

    def is_abnormal(self, url: str) -> bool:
        with self._lock:
            return self._is_abnormal_locked(url)

    def _is_abnormal_locked(self, url: str) -> bool:
        return self._health.get(proxy_key(url), {}).get("consecutive_failures", 0) >= FAILURE_THRESHOLD

    def _health_view_locked(self, url: str) -> dict:
        health = self._health.get(proxy_key(url), {})
        return {
            "abnormal": health.get("consecutive_failures", 0) >= FAILURE_THRESHOLD,
            "successes": health.get("successes", 0),
            "failures": health.get("failures", 0),
            "consecutive_failures": health.get("consecutive_failures", 0),
            "last_error": health.get("last_error", ""),
            "last_failure_at": health.get("last_failure_at"),
            "last_success_at": health.get("last_success_at"),
        }

    # ── 平均分配 ──────────────────────────────────────────
    def reserve(
        self,
        candidates: list[str],
        count: int,
        count_accounts: Callable[[], dict[str, int]],
        max_per_proxy: int | None = None,
    ) -> list[str]:
        """把 count 个新账号分到候选代理并预留名额：每次给“已入库账号 + 其它批次预留 + 本批已分配”最少的，
        并列按候选顺序（前端提交前把顺序打乱，平手就是随机挑），每个代理不超过 max_per_proxy。
        停用的代理不参与；异常代理先跳过，候选全部异常时仍在它们之间分配，不退回直连。
        名额不够抛 CapacityError，什么都不预留。

        count_accounts 只应返回占名额的账号（account_service.proxy_active_account_counts）：
        异常、禁用的账号不发请求，不挤占新账号。

        返回候选里的原始写法。账号入库（或登录失败）后必须对每个结果调用 release，否则名额一直占着。
        count_accounts 在锁内调用：入库后再 release，最坏只是短暂多算，不会少算。
        """
        unique: dict[str, str] = {}
        for url in candidates:
            if url.strip():
                unique.setdefault(proxy_key(url), url.strip())
        options = list(unique.values())
        if not options:
            raise ValueError("平均分配至少要选一个代理")
        with self._lock:
            enabled = [url for url in options if not (self._find_locked(url) or {}).get("disabled")]
            if not enabled:
                raise ValueError("所选代理都已停用")
            usable = [url for url in enabled if not self._is_abnormal_locked(url)] or enabled
            counts = _counts_by_key(count_accounts())
            loads = {url: counts.get(proxy_key(url), 0) + self._reserved.get(proxy_key(url), 0) for url in usable}
            assigned = pick_least_loaded(usable, loads, count, max_per_proxy)
            for pick in assigned:
                self._reserved[proxy_key(pick)] = self._reserved.get(proxy_key(pick), 0) + 1
            return assigned

    def release(self, urls: list[str]) -> None:
        with self._lock:
            for url in urls:
                key = proxy_key(url)
                left = self._reserved.get(key, 0) - 1
                if left > 0:
                    self._reserved[key] = left
                else:
                    self._reserved.pop(key, None)

proxy_list = ProxyList(DATA_DIR / "proxies.json")
