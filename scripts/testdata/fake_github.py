"""The parts of GitHub's releases API that release.sh and gh use, for release_test.sh.

It is an HTTP proxy: gh talks plain HTTP to the host github.localhost, and HTTP_PROXY sends that
here. Requests to /_test/ control it. Usage: fake_github.py <directory to write the port to>
"""

import http.server
import json
import os
import sys
import threading
import urllib.parse

API = "http://api.github.localhost/repos/owner/repo/releases"
UPLOAD = "http://uploads.github.localhost/releases"
lock = threading.Lock()
releases, state = {}, {"fail": "", "id": 0}


def add(author, **fields):
    state["id"] += 1
    releases[state["id"]] = {
        "id": state["id"], "author": {"login": author}, "assets": [],
        "html_url": "http://github.localhost/release", "url": f"{API}/{state['id']}",
        "upload_url": f"{UPLOAD}/{state['id']}/assets{{?name,label}}", **fields}
    return releases[state["id"]]


def control(action, body):
    published = [r for r in releases.values() if not r["draft"]]
    if action == "reset":
        releases.clear()
        state["fail"] = ""
    elif action == "fail":
        state["fail"] = body
    elif action == "draft":
        add(body, tag_name="v0.5.0", draft=True)
    elif action == "state":
        return f"{len(published)} {len(releases) - len(published)}"
    elif action == "notes":
        return published[0]["body"]
    elif action == "assets":
        return "\n".join(sorted(f"{a['name']}|{a['label']}" for a in published[0]["assets"]))
    return ""


class Handler(http.server.BaseHTTPRequestHandler):
    def handle_request(self):
        body = self.rfile.read(int(self.headers.get("content-length") or 0))
        with lock:
            self.respond(body)

    def respond(self, body):
        url = urllib.parse.urlparse(self.path)
        if url.path.startswith("/_test/"):
            return self.reply(200, control(url.path[7:], body.decode()).encode(), "text/plain")
        if not self.headers.get("authorization"):
            return self.reply(401, {"message": "no token"})
        at = f"{self.command} {url.scheme}://{url.netloc}{url.path}"
        rid = next((int(p) for p in url.path.split("/") if p.isdigit()), 0)
        if at == f"GET {API}":
            return self.reply(500, {}) if state["fail"] == "list" else self.reply(200, list(releases.values()))
        if at == f"POST {API}":
            return self.reply(201, add("github-actions[bot]", **json.loads(body)))
        if rid in releases and at == f"POST {UPLOAD}/{rid}/assets":
            # The first file arrives and the rest fail.
            if state["fail"] == "upload" and releases[rid]["assets"]:
                return self.reply(422, {"message": "upload failed"})
            query = dict(urllib.parse.parse_qsl(url.query))
            asset = {"name": query["name"], "label": query.get("label", ""), "size": len(body)}
            releases[rid]["assets"].append(asset)
            return self.reply(201, asset)
        if rid in releases and at == f"PATCH {API}/{rid}":
            if state["fail"] == "publish":
                return self.reply(500, {"message": "publish failed"})
            releases[rid].update(json.loads(body))
            return self.reply(200, releases[rid])
        if rid in releases and at == f"DELETE {API}/{rid}":
            del releases[rid]
            return self.reply(204, b"")
        print("fake_github: unexpected request:", at, file=sys.stderr)
        return self.reply(404, {"message": "not found"})

    do_GET = do_POST = do_PATCH = do_DELETE = handle_request

    def reply(self, code, body, kind="application/json"):
        data = body if isinstance(body, bytes) else json.dumps(body).encode()
        self.send_response(code)
        self.send_header("content-type", kind)
        self.send_header("content-length", str(len(data)))
        try:
            self.end_headers()
            self.wfile.write(data)
        except ConnectionError:
            pass  # gh drops its other uploads once one has failed

    def log_message(self, *args):
        pass


server = http.server.ThreadingHTTPServer(("127.0.0.1", 0), Handler)
os.makedirs(sys.argv[1], exist_ok=True)
with open(os.path.join(sys.argv[1], "port"), "w") as f:
    f.write(str(server.server_address[1]))
server.serve_forever()
