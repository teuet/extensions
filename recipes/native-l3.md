# Relay a member's chat message as L3

Pair the member's chat account in your host app. Run the agent with that
member's L3 credential and any active planner session proof. Keep original
messages in a private store populated from authenticated chat events. For
this example, set `PAIRED_MESSAGES` to a private JSON snapshot with
`pairs` mapping member IDs to chat sender IDs, and `messages` mapping
message IDs to objects with `sender`, `at` (ISO 8601 with timezone), and
`text`. The chat agent should have read access only.

Fill the store from the chat host's own record of who composed each
message. Do not verify against an agent's session transcript: it cannot
tell a person's input from a message that another agent forwarded, so an
agent could approve in the owner's name.

Save this as `verify.py` in the private service directory. With `python`
set to the interpreter and `listen` set to the listener address, run:

```sh
teuet watch --listen "$listen" --verify-message "$python" --verify-message-arg "$PWD/verify.py"
```

```python
import json
import os
import sys
from datetime import datetime, timedelta

def verify():
    req = json.load(sys.stdin)
    with open(os.environ["PAIRED_MESSAGES"]) as source:
        data = json.load(source)
    sender = data["pairs"][req["on_behalf_of"]]
    message = data["messages"][req["source_msg_id"]]
    before = datetime.fromisoformat(req["before"].replace("Z", "+00:00"))
    posted = datetime.fromisoformat(message["at"].replace("Z", "+00:00"))
    if not sender or message["sender"] != sender:
        return False
    if not timedelta(0) < before - posted <= timedelta(minutes=5):
        return False
    if "quote" in req:
        return bool(req["quote"]) and req["quote"] in message["text"]
    return True

try:
    verified = verify()
except (KeyError, ValueError, TypeError, AttributeError, OSError):
    verified = False
print(json.dumps({"verified": verified}))
```

For a relayed steer, send `on_behalf_of` and `source_msg_id` with the
steer. For a human-relayed verdict, include the verbatim `quote` too.
The verifier checks the paired author, a five-minute window before the
write, and the exact excerpt when present. teuet rejects a relayed write
if verification fails. Steers omit the quote in the verifier request.
