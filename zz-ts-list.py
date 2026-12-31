"""Every line of tests.txt has to be a name the pinned smbtorture knows; the names it is said to lack have to be missing."""
import re, subprocess, sys
image = re.search(r"smbtorture:\n    format: subunit\n    image: (\S+)", open("test/suites.yaml").read()).group(1)
run = lambda *a: subprocess.run(["docker", "run", "--rm", "--entrypoint", "smbtorture", image, *a], capture_output=True, text=True)
print(image, (run("--version").stdout.strip().split("\n") or ["?"])[0])
names = [l.strip() for l in run("--list").stdout.split("\n") if re.match(r"\s*(smb2|rpc)\.", l)]
print(len(names), "smb2 and rpc names")
known = lambda t: any(n == t or n.startswith(t + ".") for n in names)
lines = [l.split()[0] for l in open("test/smb-conformance/smbtorture/tests.txt") if l.strip() and not l.startswith("#")]
unknown = [t for t in lines if not known(t)]
print(len(lines), "lines, unknown to it:", unknown)
lacks = [t for t in ("smb2.persistent-open", "smb2.durable-open.reopen6", "smb2.notify.security") if known(t)]
print("said to be missing and there:", lacks)
for s in ("rpc.srvsvc", "rpc.wkssvc", "rpc.witness"): print(s, [n for n in names if n.startswith(s + ".")][:60])
sys.exit(1 if unknown or lacks or not names else 0)
