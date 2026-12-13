"""Build docs/index.html from the template and the recorded outputs in docs/."""
import html
from pathlib import Path

root = Path(__file__).resolve().parent.parent
read = lambda p: html.escape((root / p).read_text().strip("\n"))  # noqa: E731
page = (root / "scripts/site_template.html").read_text()
bench = read("docs/bench-load.txt") + "\n\n" + read("docs/bench-token.txt")
for k, v in {"rps": "71k to 79k", "quickstart": read("docs/quickstart-output.txt"), "bench": bench}.items():
    page = page.replace("{{" + k + "}}", v)
(root / "docs/index.html").write_text(page)
(root / "docs/.nojekyll").write_text("")
print("wrote docs/index.html")
