"""Assemble report/report.md from its parts plus generated tables, then render PDF.

Usage: python scripts/build_report.py [results_dir]
"""
import os
import subprocess
import sys

here = os.path.dirname(os.path.abspath(__file__))
root = os.path.dirname(here)
res = os.path.join(root, sys.argv[1] if len(sys.argv) > 1 else "results/aws")
rep = os.path.join(root, "report")

tables = open(os.path.join(res, "tables.md")).read()
perf = tables.split("## Stale reads")[0].split("\n", 2)[2].strip()
stale = tables.split("## Stale reads")[1].strip()
model = open(os.path.join(res, "model.md")).read().strip()

parts = [open(os.path.join(rep, f)).read() for f in ("part1.md", "part2.md", "part3.md")]
text = "\n\n".join(parts).replace("{{PERF}}", perf).replace("{{STALE}}", stale).replace("{{MODEL}}", model)
open(os.path.join(rep, "report.md"), "w").write(text)
subprocess.run([sys.executable, os.path.join(here, "md2pdf.py"), os.path.join(rep, "report.md"),
                os.path.join(rep, "hw10_report.pdf")], check=True)
