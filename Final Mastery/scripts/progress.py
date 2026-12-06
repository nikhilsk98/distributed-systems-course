#!/usr/bin/env python3
"""Render progress.html from progress.json. Usage: progress.py [phase status] [--step "text"] [--pct N] [--eta "text"]"""
import json, sys, os, html, datetime
d = os.path.dirname(os.path.abspath(__file__)) + "/.."
pj = os.path.join(d, "progress.json")
st = json.load(open(pj)) if os.path.exists(pj) else {
    "pct": 0, "eta": "", "step": "", "phases": {k: "todo" for k in "ABCDEF"}, "runs": []}
names = {"A": "Scaffold code + tracker", "B": "Tests + loadtest", "C": "Deploy to EC2",
         "D": "ChaosArena loop", "E": "README", "F": "Commit + push"}
a = sys.argv[1:]; i = 0
while i < len(a):
    if a[i] == "--step": st["step"] = a[i+1]; i += 2
    elif a[i] == "--pct": st["pct"] = int(a[i+1]); i += 2
    elif a[i] == "--eta": st["eta"] = a[i+1]; i += 2
    elif a[i] == "--run": st["runs"].append(json.loads(a[i+1])); i += 2
    else: st["phases"][a[i]] = a[i+1]; i += 2
json.dump(st, open(pj, "w"), indent=1)
col = {"todo": "#999", "in progress": "#d80", "done": "#2a2", "blocked": "#c22"}
rows = "".join(f"<tr><td>{p}</td><td>{names[p]}</td><td style='color:{col.get(s,'#000')};font-weight:bold'>{s}</td></tr>" for p, s in st["phases"].items())
runs = "".join("<tr>" + "".join(f"<td>{html.escape(str(r.get(k,'')))}</td>" for k in ["n","change","correctness","load","p95"]) + "</tr>" for r in st["runs"])
open(os.path.join(d, "progress.html"), "w").write(f"""<!DOCTYPE html><html><head><meta charset="utf-8"><meta http-equiv="refresh" content="5"><title>Album Store progress</title>
<style>body{{font-family:system-ui;margin:2em;max-width:1000px}}table{{border-collapse:collapse;margin:1em 0}}td,th{{border:1px solid #ccc;padding:4px 10px;text-align:left}}.bar{{background:#eee;height:22px;width:100%}}.fill{{background:#2a7;height:22px}}</style></head><body>
<h2>Album Store - Final Mastery</h2><div class="bar"><div class="fill" style="width:{st['pct']}%"></div></div>
<p><b>{st['pct']}% done</b> &middot; ETA: {html.escape(st['eta'])} &middot; updated {datetime.datetime.now().strftime('%H:%M:%S')}</p>
<p><b>Current step:</b> {html.escape(st['step'])}</p><table><tr><th>Phase</th><th>Name</th><th>Status</th></tr>{rows}</table>
<h3>ChaosArena runs</h3><table><tr><th>Run</th><th>Change</th><th>Correctness</th><th>Load</th><th>p95 per load scenario</th></tr>{runs}</table></body></html>""")
