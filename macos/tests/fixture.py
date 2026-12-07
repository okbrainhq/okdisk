"""Foreground service fixture for launcher failure/transition tests only."""
import argparse
import http.server
import os
import signal
import time

p = argparse.ArgumentParser()
p.add_argument('mode', choices=('slow', 'stall', 'ignore', 'crash'))
p.add_argument('port', type=int)
a = p.parse_args()
if a.mode == 'crash':
    raise SystemExit(23)
if a.mode == 'ignore':
    signal.signal(signal.SIGTERM, signal.SIG_IGN)


class Handler(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        self.send_response(200)
        self.send_header('Content-Length', '0')
        self.end_headers()


with http.server.HTTPServer(('127.0.0.1', a.port), Handler) as server:
    open('listening', 'w').close()
    if a.mode == 'slow':
        time.sleep(1.75)
    if a.mode == 'stall':
        while True:
            signal.pause()
    server.serve_forever()
