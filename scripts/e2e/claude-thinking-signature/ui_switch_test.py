"""UI check for the Claude thinking signature switches in both frontends.

For each theme (default, classic) it opens the channel edit form of a channel that
has signature verification on, then:
  A. the verify switch loads as checked and the binding switch is visible;
     turning binding on and saving persists verify=true, bind=true;
  B. re-opening shows both switches checked; turning verify off hides the
     binding switch, and saving persists verify=false, bind=false.
Screenshots of every step are written to $UI_SHOTS (default ./ui-shots).
"""
import json
import os
import re
import sys
import urllib.request
import http.cookiejar

from playwright.sync_api import sync_playwright, expect

BASE = sys.argv[1] if len(sys.argv) > 1 else "http://127.0.0.1:3000"
SHOTS = os.environ.get("UI_SHOTS", "ui-shots")
os.makedirs(SHOTS, exist_ok=True)
CHANNEL = "claude-sig-ui"
VERIFY_LABEL = "Verify Claude thinking signatures"
BIND_LABEL = "Bind thinking signatures to the conversation"

jar = http.cookiejar.CookieJar()
opener = urllib.request.build_opener(urllib.request.ProxyHandler({}), urllib.request.HTTPCookieProcessor(jar))


def api(method, path, body=None):
    data = json.dumps(body).encode() if body is not None else None
    req = urllib.request.Request(BASE + path, data=data, method=method,
                                 headers={"Content-Type": "application/json", "New-Api-User": "1"})
    with opener.open(req, timeout=60) as r:
        j = json.loads(r.read().decode())
    if not j.get("success", False):
        raise SystemExit(f"{method} {path} failed: {j}")
    return j


user = api("POST", "/api/user/login", {"username": "root", "password": "sigtest123"})["data"]
session = next(c for c in jar if c.name == "session")


def channel_by_name():
    items = api("GET", "/api/channel/?p=1&page_size=100")["data"]["items"]
    return next((c for c in items if c["name"] == CHANNEL), None)


def reset_channel():
    # Re-create the channel so every theme starts from verify=on, bind=off.
    ch = channel_by_name()
    if ch is not None:
        api("DELETE", f"/api/channel/{ch['id']}")
    api("POST", "/api/channel/", {"mode": "single", "channel": {
        "type": 14, "name": CHANNEL, "key": "sk-mock", "base_url": "http://127.0.0.1:18093",
        "models": CHANNEL, "group": "default",
        "settings": json.dumps({"claude_thinking_signature_verify": True})}})


def stored_flags():
    full = api("GET", f"/api/channel/{channel_by_name()['id']}")["data"]
    s = json.loads(full.get("settings") or "{}")
    return s.get("claude_thinking_signature_verify", False), s.get("claude_thinking_signature_bind_conversation", False)


def switch_for(page, label):
    xpath = (f"//*[normalize-space(text())='{label}']"
             "/ancestor::*[.//*[@role='switch']][1]//*[@role='switch']")
    return page.locator(f"xpath={xpath}").first


def open_edit(page, theme):
    page.goto(BASE + ("/channels" if theme == "default" else "/console/channel"))
    expect(page.get_by_text(CHANNEL, exact=True).first).to_be_visible(timeout=30000)
    edit = page.locator(
        f"xpath=//*[normalize-space(text())='{CHANNEL}']"
        "/ancestor::*[.//button[@aria-label='Edit' or normalize-space(.)='Edit']][1]"
        "//button[@aria-label='Edit' or normalize-space(.)='Edit']").first
    edit.click()
    expect(page.get_by_text(VERIFY_LABEL, exact=True)).to_be_visible(timeout=20000)
    page.get_by_text(VERIFY_LABEL, exact=True).scroll_into_view_if_needed()


def dump_page(page, theme):
    print(f"[{theme}] url: {page.url}")
    try:
        text = page.locator("body").inner_text(timeout=5000)
    except Exception as e:
        text = f"<no body text: {e}>"
    print(f"[{theme}] page text (first 2500 chars):\n{text[:2500]}")


def save(page, theme):
    name = "Update Channel" if theme == "default" else "Submit"
    page.get_by_role("button", name=name, exact=True).click()
    page.wait_for_timeout(2500)


failures = []


def check(cond, msg):
    print(("PASS  " if cond else "FAIL  ") + msg)
    if not cond:
        failures.append(msg)


with sync_playwright() as p:
    browser = p.chromium.launch()
    for theme in ("default", "classic"):
        print(f"\n=== theme: {theme} ===")
        api("PUT", "/api/option/", {"key": "theme.frontend", "value": theme})
        reset_channel()
        ctx = browser.new_context(locale="en-US", viewport={"width": 1680, "height": 1050})
        ctx.add_cookies([{"name": "session", "value": session.value, "url": BASE}])
        ctx.add_init_script(
            "window.localStorage.setItem('user', %s);"
            "window.localStorage.setItem('i18nextLng', 'en');"
            "window.localStorage.setItem('channel-advanced-settings-expanded', 'true');"
            % json.dumps(json.dumps(user)))
        page = ctx.new_page()
        try:
            # A: loads checked, binding visible, enable binding, save.
            open_edit(page, theme)
            verify = switch_for(page, VERIFY_LABEL)
            check(verify.get_attribute("aria-checked") == "true", f"[{theme}] verify switch loads as checked")
            bind = switch_for(page, BIND_LABEL)
            check(bind.is_visible(), f"[{theme}] binding switch visible while verify is on")
            check(bind.get_attribute("aria-checked") == "false", f"[{theme}] binding switch loads as unchecked")
            bind.click()
            check(bind.get_attribute("aria-checked") == "true", f"[{theme}] binding switch toggles on")
            page.screenshot(path=f"{SHOTS}/{theme}-1-bind-on.png", full_page=False)
            save(page, theme)
            check(stored_flags() == (True, True), f"[{theme}] saved verify=true bind=true (got {stored_flags()})")

            # B: reopen, both checked, verify off hides binding, save.
            page.reload()
            open_edit(page, theme)
            verify = switch_for(page, VERIFY_LABEL)
            bind = switch_for(page, BIND_LABEL)
            check(verify.get_attribute("aria-checked") == "true" and bind.get_attribute("aria-checked") == "true",
                  f"[{theme}] reopened form shows both switches checked")
            page.screenshot(path=f"{SHOTS}/{theme}-2-reopened.png", full_page=False)
            verify.click()
            check(verify.get_attribute("aria-checked") == "false", f"[{theme}] verify switch toggles off")
            check(page.get_by_text(BIND_LABEL, exact=True).count() == 0, f"[{theme}] binding switch hidden when verify is off")
            page.screenshot(path=f"{SHOTS}/{theme}-3-verify-off.png", full_page=False)
            save(page, theme)
            check(stored_flags() == (False, False), f"[{theme}] saved verify=false bind=false (got {stored_flags()})")
        except Exception as e:
            page.screenshot(path=f"{SHOTS}/{theme}-error.png", full_page=True)
            dump_page(page, theme)
            check(False, f"[{theme}] exception: {e}")
        ctx.close()
    browser.close()

print(f"\n{'ALL PASSED' if not failures else f'{len(failures)} FAILED'}")
sys.exit(1 if failures else 0)
