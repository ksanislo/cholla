"""Plays GitHub's releases for deploy.sh: /releases/latest leads to the full release named in /var/tmp/latest."""
import http.server, json, os, pathlib

os.chdir("/www")


class Handler(http.server.SimpleHTTPRequestHandler):
    def go(self, answer):
        if self.path == "/releases/latest":
            self.send_response(302)
            self.send_header("Location", "/releases/tag/cholla-v" + pathlib.Path("/var/tmp/latest").read_text().strip())
            self.end_headers()
        elif self.path.startswith("/api/releases"):
            # In the order of the folder, which is not the order of the versions.
            text = json.dumps([{"tag_name": name} for name in sorted(os.listdir("releases/download"))], indent=1).encode()
            self.send_response(200)
            self.send_header("Content-Length", str(len(text)))
            self.end_headers()
            self.wfile.write(text)
        elif self.path.startswith("/releases/tag/"):
            self.send_response(200)
            self.send_header("Content-Length", "0")
            self.end_headers()
        else:
            answer()

    def do_GET(self):
        self.go(super().do_GET)

    def do_HEAD(self):
        self.go(super().do_HEAD)

    def log_message(self, *args):
        pass


http.server.ThreadingHTTPServer(("127.0.0.1", 8000), Handler).serve_forever()
