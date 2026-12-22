# Private push with Apprise

Save the script as `notify.py` in a private service directory. Set
`PUSH_CONFIG` to the absolute path of a private JSON file outside the
repository. Give it an `origin` (the trusted dashboard's HTTP or HTTPS
origin), a `routes` object mapping each tier to one private Apprise URL,
and a `seen` path for a private local delivery log. Use HTTPS outside a
loopback test. Keep the log in a directory writable only by the service
account. teuet supplies no recipient field, so pick destinations suitable
for everyone served by that notifier.

Run with `python` set to the interpreter that has Apprise 2.4.0 installed. From the
private service directory, with `listen` set to your listener address:

```sh
teuet serve --listen "$listen" --notifier "$python" --notifier-arg "$PWD/notify.py"
```

```python
import fcntl
import json
import os
import sys
from urllib.parse import urljoin, urlsplit
import apprise
def deliver():
    with open(os.environ["PUSH_CONFIG"]) as config:
        cfg = json.load(config)
    req = json.loads(sys.stdin.readline())
    origin = urlsplit(cfg["origin"])
    if (origin.scheme not in ("http", "https") or not origin.hostname
            or origin.username is not None or origin.path not in ("", "/")
            or origin.query or origin.fragment):
        return False, "invalid origin"
    link = req.get("link", "")
    target = urlsplit(link)
    if target.scheme or target.netloc or link.startswith("//") or "\\" in link or any(ord(c) < 33 for c in link):
        return False, "untrusted link"
    body = req["text"] + ("\n" + urljoin(origin.geturl().rstrip("/") + "/", link) if link else "")
    destination = cfg["routes"].get(req["tier"])
    push = apprise.Apprise()
    if not destination or not push.add(destination):
        return False, "missing or invalid tier destination"
    key = json.dumps(req["delivery_id"]) + "\n" if req.get("delivery_id") else None
    with open(cfg["seen"], "a+") as seen:
        fcntl.flock(seen, fcntl.LOCK_EX)
        seen.seek(0)
        if key and any(row == key for row in seen):
            return True, "duplicate"
        if not push.notify(body=body):
            return False, "provider failed"
        if key:
            seen.write(key)
    return True, "sent"
try:
    accepted, reason = deliver()
except (KeyError, ValueError, TypeError, OSError):
    accepted, reason = False, "invalid request or local configuration"
print(json.dumps({"accepted": accepted, "reason": reason}))
```

The log records successful sends. A crash between provider acceptance and
the log write can cause a repeat.

These are the installed Apprise plugins' templates. The forms were checked
by parsing with dummy values. Only the local test receiver received a push.

| Plugin | Schema | Templates |
| --- | --- | --- |
| Feishu | `feishu` | `{schema}://{token}` |
| WeCom Bot | `wecombot` | `{schema}://{key}` |
| ntfy | `ntfy`, `ntfys` | `{schema}://{topic}`, `{schema}://{host}/{targets}`, `{schema}://{host}:{port}/{targets}`, `{schema}://{user}@{host}/{targets}`, `{schema}://{user}@{host}:{port}/{targets}`, `{schema}://{user}:{password}@{host}/{targets}`, `{schema}://{user}:{password}@{host}:{port}/{targets}`, `{schema}://{token}@{host}/{targets}`, `{schema}://{token}@{host}:{port}/{targets}` |
| Bark | `bark`, `barks` | `{schema}://{host}/{targets}`, `{schema}://{host}:{port}/{targets}`, `{schema}://{user}:{password}@{host}/{targets}`, `{schema}://{user}:{password}@{host}:{port}/{targets}` |
