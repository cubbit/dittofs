"""Query and write the facts of a MemPalace palace's knowledge graph from a shell.

The palace is the directory MEMPALACE_PALACE names; its graph is
knowledge_graph.sqlite3 inside it. Run with MemPalace's own Python, the one
`uv tool install mempalace` made (`uvx --from mempalace python` also works, on a copy it downloads):

  PY="$(uv tool dir)/mempalace/bin/python"
  $PY kg.py query pkg/journal [--as-of 2026-12-01]
  $PY kg.py add pkg/journal audited "2026-12-16 at a5af228fa: ..." [--from T] [--source PATH]
  $PY kg.py supersede pkg/journal decision "<old fact>" "<new fact>" [--at T]
  $PY kg.py invalidate pkg/journal decision "<fact>" [--ended T]
  $PY kg.py timeline [pkg/journal] [--limit 100]

A time is an ISO date or a UTC instant (2026-12-16T09:30:00Z). It defaults to now, in UTC, and
a time in the future is refused: a fact that starts later is hidden from every current query.
"""
import argparse
import json
import os
import sys
from datetime import datetime, timezone

from mempalace.knowledge_graph import KnowledgeGraph


def instant(value):
    """Now in UTC when value is empty; otherwise value, refused when it lies in the future."""
    now = datetime.now(timezone.utc)
    if not value:
        return now.strftime("%Y-%m-%dT%H:%M:%SZ")
    try:
        t = datetime.fromisoformat(value.replace("Z", "+00:00"))
    except ValueError:
        sys.exit(f"kg.py: {value!r} is not an ISO date or time")
    if t.tzinfo is None:
        t = t.replace(tzinfo=timezone.utc)
    if t > now:
        sys.exit(f"kg.py: {value!r} is in the future; facts take the real UTC time (date -u)")
    return value


palace = os.environ.get("MEMPALACE_PALACE", "")
if not palace or not os.path.isdir(palace):
    sys.exit("kg.py: set MEMPALACE_PALACE to an existing palace directory")

ap = argparse.ArgumentParser(description="MemPalace knowledge graph, from a shell")
sub = ap.add_subparsers(dest="cmd", required=True)
q = sub.add_parser("query", help="facts about an entity, both directions")
q.add_argument("entity")
q.add_argument("--as-of")
a = sub.add_parser("add", help="add a fact")
a.add_argument("s")
a.add_argument("p")
a.add_argument("o")
a.add_argument("--from", dest="valid_from")
a.add_argument("--source")
s = sub.add_parser("supersede", help="close a fact and open its successor at one instant")
s.add_argument("s")
s.add_argument("p")
s.add_argument("old")
s.add_argument("new")
s.add_argument("--at")
s.add_argument("--source")
i = sub.add_parser("invalidate", help="close a fact")
i.add_argument("s")
i.add_argument("p")
i.add_argument("o")
i.add_argument("--ended")
t = sub.add_parser("timeline", help="facts in time order, of one entity or all")
t.add_argument("entity", nargs="?")
t.add_argument("--limit", type=int, default=100)
args = ap.parse_args()

with KnowledgeGraph(db_path=os.path.join(palace, "knowledge_graph.sqlite3")) as kg:
    if args.cmd == "query":
        as_of = instant(args.as_of) if args.as_of else None
        out = kg.query_entity(args.entity, as_of=as_of, direction="both")
    elif args.cmd == "add":
        out = kg.add_triple(args.s, args.p, args.o, valid_from=instant(args.valid_from), source_file=args.source)
    elif args.cmd == "supersede":
        out = kg.supersede(args.s, args.p, args.old, args.new, at=instant(args.at), source_file=args.source)
    elif args.cmd == "invalidate":
        out = kg.invalidate(args.s, args.p, args.o, ended=instant(args.ended))
    else:
        out = kg.timeline(args.entity, limit=args.limit)
print(json.dumps(out, indent=1, default=str))
