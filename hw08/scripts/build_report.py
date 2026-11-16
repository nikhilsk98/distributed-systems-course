#!/usr/bin/env python3
"""Render report/report.md to report/report.pdf.

Markdown -> HTML (python-markdown, images inlined as data URIs) -> PDF via
headless Chrome's print-to-pdf. No LaTeX needed.

    .venv/bin/python scripts/build_report.py
"""
import base64
import html
import mimetypes
import os
import re
import subprocess
import tempfile

import markdown

ROOT = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
SRC = os.path.join(ROOT, "report", "report.md")
OUT = os.path.join(ROOT, "report", "report.pdf")
CHROME = "/Applications/Google Chrome.app/Contents/MacOS/Google Chrome"

CSS = """
@page { size: Letter; margin: 0.7in 0.75in; }
body { font-family: -apple-system, "Helvetica Neue", Arial, sans-serif; font-size: 10.5pt;
       line-height: 1.45; color: #1f1f1f; }
h1 { font-size: 17pt; border-bottom: 2px solid #2a78d6; padding-bottom: 3px; margin-top: 26px;
     page-break-after: avoid; }
h2 { font-size: 13pt; margin-top: 18px; page-break-after: avoid; }
.title { text-align: center; margin: 0 0 18px 0; }
.title h1 { border: none; font-size: 20pt; margin: 0; }
.title p { margin: 2px 0; color: #555; }
table { border-collapse: collapse; margin: 8px 0 10px 0; font-size: 9.3pt; width: 100%;
        page-break-inside: avoid; }
th, td { border: 1px solid #cfcfca; padding: 3px 6px; text-align: left; vertical-align: top; }
th { background: #eef3fb; }
code { font-family: Menlo, monospace; font-size: 8.8pt; background: #f3f3f0; padding: 0 2px; border-radius: 3px; }
figure { margin: 10px 0 14px 0; page-break-inside: avoid; text-align: center; }
figure img { max-width: 100%; max-height: 3.9in; }
figcaption { font-size: 9pt; color: #555; margin-top: 3px; }
li { margin: 2px 0; }
"""


def inline_images(md_text):
    def repl(m):
        alt, path = m.group(1), m.group(2)
        full = os.path.normpath(os.path.join(ROOT, "report", path))
        mime = mimetypes.guess_type(full)[0] or "image/png"
        data = base64.b64encode(open(full, "rb").read()).decode()
        return (f'<figure><img src="data:{mime};base64,{data}" alt="{html.escape(alt)}">'
                f"<figcaption>{html.escape(alt)}</figcaption></figure>")
    return re.sub(r"!\[([^\]]*)\]\(([^)]+)\)", repl, md_text)


def main():
    text = open(SRC).read()
    meta = {}
    if text.startswith("---"):
        _, front, text = text.split("---", 2)
        for line in front.strip().splitlines():
            k, v = line.split(":", 1)
            meta[k.strip()] = v.strip().strip('"')
    body = markdown.markdown(inline_images(text), extensions=["tables", "fenced_code", "sane_lists"])
    title = (f'<div class="title"><h1>{html.escape(meta.get("title", ""))}</h1>'
             f'<p>{html.escape(meta.get("subtitle", ""))}</p>'
             f'<p>{html.escape(meta.get("author", ""))} &middot; {html.escape(meta.get("date", ""))}</p></div>')
    doc = (f'<!doctype html><html><head><meta charset="utf-8"><title>{html.escape(meta.get("title", "Report"))}'
           f"</title><style>{CSS}</style></head><body>{title}{body}</body></html>")
    with tempfile.NamedTemporaryFile("w", suffix=".html", delete=False) as f:
        f.write(doc)
        tmp = f.name
    subprocess.run([CHROME, "--headless=new", "--disable-gpu", "--no-pdf-header-footer",
                    f"--print-to-pdf={OUT}", f"file://{tmp}"], check=True,
                   stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
    os.unlink(tmp)
    print(f"wrote {OUT} ({os.path.getsize(OUT) // 1024} KB)")


if __name__ == "__main__":
    main()
