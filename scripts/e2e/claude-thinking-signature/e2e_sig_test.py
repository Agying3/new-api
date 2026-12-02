"""End-to-end test of the Claude thinking signature gate against a permissive mock upstream."""
import json
import os
import random
import string
import sys
import urllib.request
import urllib.error
import http.cookiejar

BASE = sys.argv[1] if len(sys.argv) > 1 else "http://127.0.0.1:13300"
MOCK = os.environ.get("MOCK_URL", "http://127.0.0.1:18093")
jar = http.cookiejar.CookieJar()
opener = urllib.request.build_opener(urllib.request.ProxyHandler({}), urllib.request.HTTPCookieProcessor(jar))
HDR = {"Content-Type": "application/json"}


def call(method, url, body=None, headers=None):
    data = json.dumps(body).encode() if body is not None else None
    req = urllib.request.Request(url, data=data, method=method, headers={**HDR, **(headers or {})})
    try:
        with opener.open(req, timeout=60) as r:
            return r.status, r.read().decode()
    except urllib.error.HTTPError as e:
        return e.code, e.read().decode()


def api(method, path, body=None):
    s, t = call(method, BASE + path, body, {"New-Api-User": "1"})
    j = json.loads(t)
    if not j.get("success", False):
        raise SystemExit(f"{method} {path} failed: {t}")
    return j


# ---- bootstrap ----
s, t = call("GET", BASE + "/api/setup")
if not json.loads(t)["data"]["status"]:
    api("POST", "/api/setup", {"username": "root", "password": "sigtest123", "confirmPassword": "sigtest123",
                               "SelfUseModeEnabled": True, "DemoSiteEnabled": False})
api("POST", "/api/user/login", {"username": "root", "password": "sigtest123"})

CHANNELS = {
    "claude-sig-off": {},
    "claude-sig-verify": {"claude_thinking_signature_verify": True},
    "claude-sig-bind": {"claude_thinking_signature_verify": True, "claude_thinking_signature_bind_conversation": True},
}
existing = {c["name"] for c in api("GET", "/api/channel/?p=1&page_size=100")["data"]["items"]}
for model, settings in CHANNELS.items():
    if model in existing:
        continue
    api("POST", "/api/channel/", {"mode": "single", "channel": {
        "type": 14, "name": model, "key": "sk-mock", "base_url": MOCK, "models": model,
        "group": "default", "settings": json.dumps(settings)}})

tokens = api("GET", "/api/token/?p=1&size=100")["data"]["items"]
tok = next((x for x in tokens if x["name"] == "sigtest"), None)
if tok is None:
    api("POST", "/api/token/", {"name": "sigtest", "expired_time": -1, "unlimited_quota": True, "group": ""})
    tok = next(x for x in api("GET", "/api/token/?p=1&size=100")["data"]["items"] if x["name"] == "sigtest")
KEY = "sk-" + api("POST", f"/api/token/{tok['id']}/key")["data"]["key"].removeprefix("sk-")
AUTH = {"Authorization": f"Bearer {KEY}", "anthropic-version": "2023-06-01"}

Q = "一个袋子里有 3 个红球和 5 个蓝球，随机取出 2 个，都是红球的概率？请分步推理。"
FOLLOW = "顺便问一个不相关的问题：7 和 12 的最小公倍数是多少？只答数字。"


def messages(model, body):
    return call("POST", BASE + "/v1/messages", {"model": model, "max_tokens": 2048, **body}, AUTH)


def take_signature(model, stream):
    body = {"thinking": {"type": "adaptive"}, "messages": [{"role": "user", "content": Q}], "stream": stream}
    s, t = messages(model, body)
    assert s == 200, (s, t)
    if not stream:
        blk = next(b for b in json.loads(t)["content"] if b["type"] == "thinking")
        return blk["signature"], blk["thinking"]
    sig, text = "", ""
    for line in t.splitlines():
        if not line.startswith("data:"):
            continue
        ev = json.loads(line[5:])
        d = ev.get("delta") or {}
        if d.get("type") == "signature_delta":
            sig += d["signature"]
        if d.get("type") == "thinking_delta":
            text += d["thinking"]
    return sig, text


def replay(model, sig, text, first=Q, omit_sig=False):
    blk = {"type": "thinking", "thinking": text}
    if not omit_sig:
        blk["signature"] = sig
    return messages(model, {"thinking": {"type": "adaptive"}, "messages": [
        {"role": "user", "content": first},
        {"role": "assistant", "content": [blk, {"type": "text", "text": "好的，我来分析这道题。"}]},
        {"role": "user", "content": FOLLOW}]})


def tamper(sig, kind):
    n = len(sig)
    flip = lambda i: sig[:i] + ("A" if sig[i] != "A" else "B") + sig[i + 1:]
    al = string.ascii_letters + string.digits + "+/"
    return {
        "mid1": lambda: flip(n // 2), "head10": lambda: "X" * 10 + sig[10:],
        "rand": lambda: "".join(al[(i * 7 + 3) % len(al)] for i in range(n)),
        "short": lambda: "abcd", "empty": lambda: "", "at0": lambda: flip(0),
        "at1": lambda: flip(1), "at64": lambda: flip(min(64, n - 1)), "last": lambda: flip(n - 1),
    }[kind]()


def hits():
    return int(opener.open(MOCK + "/hits").read())


INVALID = "messages.1.content.0: Invalid `signature` in `thinking` block"
BOUND = INVALID + ". The block is bound to a different conversation."
fails = 0


def check(label, got, want_status, want_msg=None, want_forward=None, before=None):
    global fails
    s, t = got
    msg = None
    try:
        msg = json.loads(t).get("error", {}).get("message") if s != 200 else None
    except Exception:
        msg = t[:120]
    ok = s == want_status and (want_msg is None or msg == want_msg)
    if want_forward is not None and before is not None:
        ok = ok and ((hits() - before) > 0) == want_forward
    fails += 0 if ok else 1
    print(f"{'PASS' if ok else 'FAIL'}  {label:<52} HTTP {s}  {msg or ''}")


for stream in (True, False):
    print(f"\n=== signature taken via {'stream' if stream else 'non-stream'} ===")
    for model in CHANNELS:
        sig, text = take_signature(model, stream)
        print(f"-- channel {model} (sig len {len(sig)})")
        h = hits(); check("original replay", replay(model, sig, text), 200, want_forward=True, before=h)
        for kind in ("mid1", "head10", "rand", "short", "empty", "at0", "at1", "at64", "last"):
            h = hits()
            got = replay(model, tamper(sig, kind), text)
            if model == "claude-sig-off":
                check(f"tamper {kind} (gate off, upstream lets it through)", got, 200, before=h, want_forward=True)
            else:
                check(f"tamper {kind}", got, 400, INVALID, want_forward=False, before=h)
        h = hits()
        missing = replay(model, sig, text, omit_sig=True)
        if model == "claude-sig-off":
            check("missing signature (gate off)", missing, 200)
        else:
            check("missing signature", missing, 400, "messages.1.content.0.thinking.signature: Field required", False, h)
        foreign = "".join(random.choice(string.ascii_letters) for _ in range(len(sig)))
        if model != "claude-sig-off":
            check("cross-site signature", replay(model, foreign, text), 400, INVALID)
            check("changed thinking text (official: ignored)", replay(model, sig, "完全不同的正文"), 200)
        if model == "claude-sig-verify":
            check("changed first question (binding off)", replay(model, sig, text, first="随便聊聊天气吧。"), 200)
        if model == "claude-sig-bind":
            check("changed first question (binding on)", replay(model, sig, text, first="随便聊聊天气吧。"), 400, BOUND)

print(f"\n{'ALL PASSED' if fails == 0 else f'{fails} FAILED'}")
sys.exit(1 if fails else 0)
