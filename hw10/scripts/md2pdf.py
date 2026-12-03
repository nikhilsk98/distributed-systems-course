"""Markdown -> HTML -> PDF using python-markdown and headless Chrome.

Usage: python scripts/md2pdf.py input.md output.pdf
Images are resolved relative to the markdown file.
"""
import os
import subprocess
import sys

import markdown

CSS = """
@page { size: Letter; margin: 0.6in 0.75in; }
body { font-family: Georgia, 'Times New Roman', serif; font-size: 10.5pt; line-height: 1.38; color: #111; }
h1 { font-size: 19pt; margin: 0 0 4pt; } h2 { font-size: 14pt; margin: 14pt 0 4pt; border-bottom: 1px solid #ccc; }
h3 { font-size: 11.5pt; margin: 10pt 0 3pt; }
p, li { margin: 3pt 0; } code { font-family: Menlo, monospace; font-size: 8.8pt; background: #f3f3f3; padding: 0 2px; }
pre { background: #f5f5f5; padding: 6px; font-size: 8.5pt; white-space: pre-wrap; }
table { border-collapse: collapse; font-size: 8.3pt; margin: 6pt 0; width: 100%; page-break-inside: avoid; }
th, td { border: 1px solid #bbb; padding: 1px 4px; text-align: left; } th { background: #eee; white-space: nowrap; }
img { max-width: 100%; max-height: 4.55in; display: block; margin: 4pt auto; page-break-inside: avoid; }
.pb { page-break-before: always; }
.fig, .keep { page-break-inside: avoid; break-inside: avoid; margin: 8pt 0; }
.fig img { margin-bottom: 0; }
.cap { text-align: center; font-size: 9.5pt; font-style: italic; margin: 2pt 0 4pt; }
.legend { font-size: 8.8pt; margin: 2pt 0; }
h3 { page-break-after: avoid; break-after: avoid; }
.split table { page-break-inside: auto; break-inside: auto; }
tr { break-inside: avoid; page-break-inside: avoid; }
.flow { margin: 4pt 0; }
.flow img { margin: 0 auto; }
.flow > p:first-child { margin-bottom: 0; break-after: avoid; page-break-after: avoid; break-inside: avoid; }
.flow .cap { break-before: avoid; page-break-before: avoid; break-after: avoid; page-break-after: avoid; }
.flow p { orphans: 2; widows: 2; }
"""
CHROME = "/Applications/Google Chrome.app/Contents/MacOS/Google Chrome"


def main(src, dst):
    text = open(src, encoding="utf-8").read()
    body = markdown.markdown(text, extensions=["tables", "fenced_code", "sane_lists", "md_in_html"])
    html_path = os.path.splitext(os.path.abspath(dst))[0] + ".html"
    base = os.path.dirname(os.path.abspath(src))
    with open(html_path, "w", encoding="utf-8") as f:
        f.write(f"<!doctype html><html><head><meta charset='utf-8'><base href='file://{base}/'>"
                f"<style>{CSS}</style></head><body>{body}</body></html>")
    subprocess.run([CHROME, "--headless=new", "--disable-gpu", "--no-pdf-header-footer",
                    f"--print-to-pdf={os.path.abspath(dst)}", "file://" + html_path],
                   check=True, capture_output=True)
    os.remove(html_path)
    print("wrote", dst)


if __name__ == "__main__":
    main(sys.argv[1], sys.argv[2])
