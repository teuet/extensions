# Write a scheduled brief

Save this script as `brief.py`. Have the host app's scheduler run it with
Python from its private working directory. Set `TEUET_SERVER` to the team
URL and `OPERATOR_TOKEN_FILE` to a private operator bearer token file.
The scheduler controls when it runs and where the resulting brief goes.
The script calls only `progress` and `attention`.

```python
import json
import os
from pathlib import Path
import subprocess
import tempfile

def rpc(method, params=None, request_id=1):
    return dict(jsonrpc="2.0", id=request_id, method=method, params=params or {})

def tool(request_id, name):
    return rpc("tools/call", {"name": name, "arguments": {}}, request_id)

requests = [
    rpc("initialize", {"protocolVersion": "2024-11-05", "capabilities": {},
                       "clientInfo": {"name": "scheduled-brief", "version": "1"}}),
    {"jsonrpc": "2.0", "method": "notifications/initialized"},
    rpc("tools/list", request_id=2),
    tool(3, "progress"),
    tool(4, "attention"),
]
lines = "\n".join(map(json.dumps, requests)) + "\n"
command = ["teuet", "--server", os.environ["TEUET_SERVER"],
           "--token-file", os.environ["OPERATOR_TOKEN_FILE"], "mcp"]
output = subprocess.run(command, input=lines, text=True, capture_output=True,
                        check=True, timeout=30).stdout
replies = {row["id"]: row for row in map(json.loads, output.splitlines())}
init = replies[1]["result"]
if (init["protocolVersion"], init["serverInfo"]["version"]) != ("2024-11-05", "1"):
    raise RuntimeError("Unsupported MCP version")
names = {item["name"] for item in replies[2]["result"]["tools"]}
if not {"progress", "attention"} <= names:
    raise RuntimeError("Operator tools unavailable")

def view(request_id):
    result = replies[request_id]["result"]
    if result.get("isError"):
        raise RuntimeError(result["content"][0]["text"])
    data = json.loads(result["content"][0]["text"])
    if data["contract_version"] != 4:
        raise RuntimeError("Unsupported view version")
    return data

progress, attention = view(3), view(4)
runs = progress["active_runs"]
active = len(runs["value"] or []) if "value" in runs and not runs.get("stale") else "unavailable"
with tempfile.NamedTemporaryFile(dir=".", mode="w", encoding="utf-8", delete=False) as file:
    temporary = Path(file.name)
    try:
        file.write(f"Active runs: {active}\nAttention items: {len(attention['items'] or [])}\n")
        file.close()
        temporary.replace("brief.txt")
    finally:
        temporary.unlink(missing_ok=True)
```
