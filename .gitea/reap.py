#!/usr/bin/env python3
"""Run a command as the reaper of its orphaned descendants: reap.py CMD [ARG...].

CI only. Several tests kill a process tree and then check, with a signal-0
probe, that an orphaned grandchild is gone. An orphan is handed to PID 1 to
reap, and the CI job container's PID 1 (`tail -f /dev/null`) never reaps, so
the dead process stays a zombie and the probe keeps succeeding. This makes
itself the subreaper, as init is on an ordinary host, and exits with the
command's status.
"""
import ctypes
import os
import sys

PR_SET_CHILD_SUBREAPER = 36

if len(sys.argv) < 2:
    sys.exit("usage: reap.py CMD [ARG...]")
if ctypes.CDLL(None, use_errno=True).prctl(PR_SET_CHILD_SUBREAPER, 1, 0, 0, 0) != 0:
    sys.exit("prctl(PR_SET_CHILD_SUBREAPER) failed")
child = os.fork()
if child == 0:
    os.execvp(sys.argv[1], sys.argv[1:])
while True:
    pid, status = os.wait()
    if pid == child:
        sys.exit(os.waitstatus_to_exitcode(status))
