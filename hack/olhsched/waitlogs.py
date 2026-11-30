"""Wait until each named log under LOGDIR holds the exit line in-slot.sh
writes, or LIMIT seconds pass, then say which ones do. For a run.sh put in the
background: a build-slot wrapper's own process is not the run, so waiting on it
reports a run finished while it is still going.

usage: waitlogs.py LIMIT LOGDIR LOG...
"""
import os
import sys
import time

limit = float(sys.argv[1])
logdir = sys.argv[2]
logs = sys.argv[3:]
end = time.monotonic() + limit


def done(name):
    try:
        with open(os.path.join(logdir, name), errors="replace") as f:
            return "exit=" in f.read()[-200:]
    except OSError:
        return False


while time.monotonic() < end and not all(done(n) for n in logs):
    time.sleep(5)
for n in logs:
    print(n, "done" if done(n) else "not done")
