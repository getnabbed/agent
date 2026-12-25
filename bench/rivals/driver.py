#!/usr/bin/env python3
"""Run SABnzbd or NZBGet headless on one NZB and time NZB handed over -> finished file.

usage: driver.py sabnzbd|nzbget NZB HOST PORT USER PASS CONNS OUTDIR

Called by run_sabnzbd.sh and run_nzbget.sh, which bench/cmd/benchrun calls. Prints exactly one
JSON line on stdout. Everything else goes to stderr and to OUTDIR/_bench/ (program log, config
used, time-stamped log lines). USER and PASS may be empty for a server that asks for none.

Nothing is installed or changed outside OUTDIR: each run starts the program with a new
configuration, state and data directories under OUTDIR, on a free loopback port, and stops it
at the end. An existing SABnzbd or NZBGet on the machine is not touched.

Where the programs are (environment; bench/pi.sh sets these):
  SAB_PYTHON     Python that has SABnzbd's requirements (a virtual environment's bin/python)
  SAB_SRC        directory holding SABnzbd.py
  NZBGET_BIN     the nzbget executable
  NZBGET_SHARE   directory holding NZBGet's webui/ and its configuration template: the
                 directory the official installer unpacks to (webui/nzbget.conf.template), or
                 share/nzbget of a build from source or a distribution package (nzbget.conf)
  UNRAR_DIR      directory holding the unrar both programs are given (put first on PATH)

Switches (environment):
  FAIR_DEFAULTS=1        keep the program's defaults, as a fresh install by the official route
                         ends up, except the server and connection settings
  NZBGET_RAW_DEFAULTS=1  with FAIR_DEFAULTS: skip what NZBGet's Linux installer tunes by machine
  SAB_PIPELINING=N       SABnzbd "Articles per request" in the tuned profile (default 2)
  SAB_EXTRA="k=v,k=v"    extra [misc] settings for SABnzbd (experiments)
  NZBGET_EXTRA="K=V,K=V" extra nzbget.conf settings (experiments)
  NNTP_TLS=1             talk TLS to the news server, without verifying its certificate
  TIMEOUT=seconds        give up after this long (default 3600)
  KEEP_STATE=1           keep OUTDIR/_state (config, queue, history) after the run

The tuned settings and the reason for each are in bench/README.md and in the "settings" field
of the JSON line.
"""
import base64
import json
import os
import re
import shutil
import signal
import socket
import subprocess
import sys
import threading
import time
import urllib.parse
import urllib.request

NNTP_TLS = os.environ.get("NNTP_TLS", "") not in ("", "0")
SAB_PYTHON = os.environ.get("SAB_PYTHON", "")
SAB_SRC = os.environ.get("SAB_SRC", "")
NZBGET_BIN = os.environ.get("NZBGET_BIN", "")
NZBGET_SHARE = os.environ.get("NZBGET_SHARE", "")
UNRAR_DIR = os.environ.get("UNRAR_DIR", "")

FAIR_DEFAULTS = os.environ.get("FAIR_DEFAULTS", "") not in ("", "0")
TIMEOUT = float(os.environ.get("TIMEOUT", "3600"))
KEEP_STATE = os.environ.get("KEEP_STATE", "") not in ("", "0")
POLL = 0.01          # seconds between looks at the completion signal (passive file stats)
SAMPLE = 0.05        # seconds between memory samples
TICK = os.sysconf("SC_CLK_TCK")
PAGE = os.sysconf("SC_PAGE_SIZE")

NO_PROXY = urllib.request.build_opener(urllib.request.ProxyHandler({}))


def log(*a):
    print("[driver]", *a, file=sys.stderr, flush=True)


def free_port():
    s = socket.socket()
    s.bind(("127.0.0.1", 0))
    p = s.getsockname()[1]
    s.close()
    return p


def proc_cpu(pid):
    """user+sys seconds of the process (all threads) plus its reaped children."""
    with open(f"/proc/{pid}/stat") as f:
        rest = f.read().rsplit(")", 1)[1].split()
    ut, st, cut, cst = (int(rest[i]) for i in (11, 12, 13, 14))
    return (ut + st + cut + cst) / TICK


def tree_pids(pid):
    out, todo = [], [pid]
    while todo:
        p = todo.pop()
        out.append(p)
        try:
            for t in os.listdir(f"/proc/{p}/task"):
                with open(f"/proc/{p}/task/{t}/children") as f:
                    todo.extend(int(x) for x in f.read().split())
        except OSError:
            pass
    return out


def tree_stats(pid):
    """(sum of RSS bytes, sum of user+sys seconds of live processes) over the process tree."""
    rss, cpu = 0, 0.0
    for p in tree_pids(pid):
        try:
            with open(f"/proc/{p}/statm") as f:
                rss += int(f.read().split()[1]) * PAGE
            with open(f"/proc/{p}/stat") as f:
                rest = f.read().rsplit(")", 1)[1].split()
            cpu += (int(rest[11]) + int(rest[12])) / TICK
        except (OSError, IndexError, ValueError):
            pass
    return rss, cpu


class Sampler(threading.Thread):
    """Samples the summed RSS of the program's process tree."""

    def __init__(self, pid):
        super().__init__(daemon=True)
        self.pid = pid
        self.peak = 0
        self.window_peak = 0
        self.in_window = False
        self.stop = False

    def run(self):
        while not self.stop:
            rss, _ = tree_stats(self.pid)
            self.peak = max(self.peak, rss)
            if self.in_window:
                self.window_peak = max(self.window_peak, rss)
            time.sleep(SAMPLE)


class LogTail(threading.Thread):
    """Follows a log file and stamps each new line with the time it was seen."""

    def __init__(self, path):
        super().__init__(daemon=True)
        self.path = path
        self.lines = []      # (monotonic, text)
        self.stop = False
        self.cond = threading.Condition()

    def run(self):
        f = None
        buf = b""
        while not self.stop:
            if f is None:
                try:
                    f = open(self.path, "rb")
                except OSError:
                    time.sleep(POLL)
                    continue
            chunk = f.read()
            if chunk:
                now = time.monotonic()
                buf += chunk
                *full, buf = buf.split(b"\n")
                with self.cond:
                    for ln in full:
                        self.lines.append((now, ln.decode("utf-8", "replace")))
                    self.cond.notify_all()
            else:
                time.sleep(POLL)

    def find(self, pattern, start=0):
        rx = re.compile(pattern)
        for i in range(start, len(self.lines)):
            if rx.search(self.lines[i][1]):
                return i
        return -1


def wait_idle(pid, quiet=1.0, limit=30.0):
    """Wait until the program's tree uses <3% of one core over `quiet` seconds."""
    end = time.monotonic() + limit
    while time.monotonic() < end:
        a = tree_stats(pid)[1]
        time.sleep(quiet)
        b = tree_stats(pid)[1]
        if b - a <= 0.03 * quiet:
            return True
    return False


def list_files(path):
    out = []
    if os.path.isfile(path):
        return [path]
    for root, _dirs, files in os.walk(path):
        for fn in files:
            out.append(os.path.join(root, fn))
    return sorted(out)


def tool_version(cmd, rx):
    try:
        out = subprocess.run(cmd, capture_output=True, text=True, timeout=10).stdout
        m = re.search(rx, out)
        return m.group(0).strip() if m else out.strip().splitlines()[0]
    except Exception as e:  # noqa
        return f"unknown ({e})"


def find_unrar():
    """The unrar both programs are given: the one in UNRAR_DIR, else the first on PATH."""
    if UNRAR_DIR:
        return os.path.join(UNRAR_DIR, "unrar")
    return shutil.which("unrar") or "unrar"


def need(**paths):
    """Fail early, saying which setting is missing, when a program's location is not given."""
    for var, path in paths.items():
        if not path or not os.path.exists(path):
            raise RuntimeError(f"{var} is not set or does not exist ({path!r}); see the top of bench/rivals/driver.py")


def parse_kv(s):
    out = {}
    for part in filter(None, (x.strip() for x in s.split(","))):
        k, _, v = part.partition("=")
        out[k.strip()] = v.strip()
    return out


class Run:
    def __init__(self, program, nzb, host, port, user, password, conns, outdir):
        self.program = program
        self.nzb = os.path.abspath(nzb)
        self.host, self.port, self.user, self.password = host, int(port), user, password
        self.conns = int(conns)
        self.outdir = os.path.abspath(outdir)
        self.state = os.path.join(self.outdir, "_state")
        self.bench = os.path.join(self.outdir, "_bench")
        self.incomplete = os.path.join(self.outdir, "incomplete")
        self.complete = os.path.join(self.outdir, "complete")
        self.proc = None
        self.result = {
            "program": program, "version": None, "wall_seconds": None, "cpu_seconds": None,
            "peak_rss_mb": None, "status": "error", "output_files": [],
            "profile": "defaults" if FAIR_DEFAULTS else "tuned", "connections": self.conns,
            "nntp_tls": NNTP_TLS,
        }

    # ---- common --------------------------------------------------------------------------
    def prepare_dirs(self):
        os.makedirs(self.outdir, exist_ok=True)
        # only directories this script owns are wiped: no state survives between runs
        for d in (self.state, self.bench, self.incomplete, self.complete):
            shutil.rmtree(d, ignore_errors=True)
            os.makedirs(d)

    def env(self):
        e = dict(os.environ)
        if UNRAR_DIR:
            e["PATH"] = UNRAR_DIR + os.pathsep + e.get("PATH", "")
        e["HOME"] = self.state
        e["LANG"] = e.get("LANG") or "C.UTF-8"
        for k in ("FAIR_DEFAULTS",):
            e.pop(k, None)
        return e

    def spawn(self, argv, cwd=None):
        out = open(os.path.join(self.bench, "console.log"), "wb")
        self.proc = subprocess.Popen(argv, stdout=out, stderr=subprocess.STDOUT, stdin=subprocess.DEVNULL,
                                     env=self.env(), cwd=cwd or self.state, start_new_session=True)
        self.sampler = Sampler(self.proc.pid)
        self.sampler.start()

    def reap(self, graceful, limit=30.0):
        """Ask the program to stop, wait for it, return its rusage (self + reaped children)."""
        pid = self.proc.pid
        try:
            graceful()
        except Exception as e:  # noqa
            log("graceful shutdown request failed:", e)
        end = time.monotonic() + limit
        ru = None
        sig_sent = False
        while True:
            wpid, _st, r = os.wait4(pid, os.WNOHANG)
            if wpid == pid:
                ru = r
                break
            if time.monotonic() > end:
                try:
                    os.killpg(pid, signal.SIGTERM if not sig_sent else signal.SIGKILL)
                except ProcessLookupError:
                    pass
                sig_sent = True
                end = time.monotonic() + 5
            time.sleep(0.02)
        self.proc.returncode = 0
        self.sampler.stop = True
        # anything left in the session (stray unrar etc.)
        try:
            os.killpg(pid, signal.SIGKILL)
        except (ProcessLookupError, PermissionError):
            pass
        return ru

    def kill(self):
        if self.proc and self.proc.returncode is None:
            try:
                os.killpg(self.proc.pid, signal.SIGKILL)
            except ProcessLookupError:
                pass
            try:
                os.wait4(self.proc.pid, 0)
            except ChildProcessError:
                pass

    def finish(self, t0, t0_epoch, t_signal, cpu0, ok, detail, final_path, extra):
        r = self.result
        cpu1 = proc_cpu(self.proc.pid)
        files = list_files(final_path) if final_path and os.path.exists(final_path) else []
        sizes = {f: os.path.getsize(f) for f in files}
        # full size: when the rig's expected/ folder sits next to the NZB, every expected file size
        # must be present among the output files
        size_check, size_ok = "not checked (no expected/ folder next to the NZB)", True
        exp_dir = os.path.join(os.path.dirname(self.nzb), "expected")
        if os.path.isdir(exp_dir):
            want = sorted(os.path.getsize(f) for f in list_files(exp_dir))
            have = sorted(sizes.values())
            size_ok = all(have.count(w) >= want.count(w) for w in set(want))
            size_check = "matches expected/ sizes" if size_ok else f"MISMATCH: expected sizes {want}, got {have}"
        t_files = time.monotonic()
        self.sampler.in_window = False
        # Neither program fsyncs the finished file. Measure what flushing it would have added (not part of wall_seconds).
        t_sync0 = time.monotonic()
        for fpath in files:
            try:
                fd = os.open(fpath, os.O_RDONLY)
                os.fsync(fd)
                os.close(fd)
            except OSError:
                pass
        r["fsync_after_seconds"] = round(time.monotonic() - t_sync0, 3)
        r["size_check"] = size_check
        ok = ok and size_ok if ok is not None else ok
        r["wall_seconds"] = round(t_signal - t0, 3)
        r["wall_seconds_files_checked"] = round(t_files - t0, 3)
        r["cpu_seconds"] = round(cpu1 - cpu0, 2)
        r["peak_rss_mb"] = round(self.sampler.window_peak / 1048576, 1)
        r["status"] = "ok" if ok and files and all(sizes.values()) else ("failed" if ok is False else "error")
        r["status_detail"] = detail
        r["output_files"] = files
        r["output_bytes"] = sum(sizes.values())
        r["submit_epoch"] = round(t0_epoch, 3)
        r.update(extra)

    def emit(self):
        with open(os.path.join(self.bench, "result.json"), "w") as f:
            json.dump(self.result, f, indent=1)
        print(json.dumps(self.result, separators=(",", ":")), flush=True)

    def cleanup(self):
        if not KEEP_STATE:
            shutil.rmtree(self.state, ignore_errors=True)
            shutil.rmtree(self.incomplete, ignore_errors=True)

    # ---- SABnzbd -------------------------------------------------------------------------
    def sab_api(self, timeout=30, **params):
        params.update(apikey=self.apikey, output="json")
        url = f"http://127.0.0.1:{self.ui_port}/api?" + urllib.parse.urlencode(params)
        with NO_PROXY.open(url, timeout=timeout) as resp:
            return json.loads(resp.read().decode("utf-8", "replace"))

    @staticmethod
    def sab_key(ini):
        """The API key SABnzbd saved in its ini, or "" while it has not saved one yet."""
        try:
            with open(ini, encoding="utf-8") as f:
                for line in f:
                    k, sep, v = line.partition("=")
                    if sep and k.strip() == "api_key" and line.endswith("\n"):
                        return v.strip()
        except OSError:
            pass
        return ""

    def run_sabnzbd(self):
        r = self.result
        need(SAB_PYTHON=SAB_PYTHON, SAB_SRC=os.path.join(SAB_SRC, "SABnzbd.py"))
        self.ui_port = free_port()
        # No API key goes into the ini: SABnzbd makes its own on first start and saves it there,
        # and sab_key() reads it back, so this script never puts a secret on disk.
        self.apikey = ""
        ini = os.path.join(self.state, "sabnzbd.ini")
        misc = {
            "download_dir": self.incomplete, "complete_dir": self.complete,
            "auto_browser": 0, "check_new_rel": 0,
        }
        nondefault = {"auto_browser": "0 (headless)", "check_new_rel": "0 (no calls home during a run)"}
        server = {"host": self.host, "port": self.port, "username": self.user, "password": self.password,
                  "connections": self.conns, "ssl": 1 if NNTP_TLS else 0, "ssl_verify": 0 if NNTP_TLS else 3,
                  "enable": 1, "displayname": "bench"}
        if FAIR_DEFAULTS:
            # A fresh install measures the download disk on its first job and switches Direct Unpack
            # on when it is fast enough. Do that same test here, before the clock starts.
            code = ("import sys; sys.path.insert(0, sys.argv[1]); "
                    "from sabnzbd.utils.diskspeed import diskspeedmeasure; print(diskspeedmeasure(sys.argv[2]))")
            out = subprocess.run([SAB_PYTHON, "-c", code, SAB_SRC, self.incomplete], capture_output=True, text=True)
            try:
                speed = float(out.stdout.strip().splitlines()[-1])
            except (ValueError, IndexError):
                speed = 0.0
            misc["direct_unpack"] = 1 if speed > 100 else 0
            misc["direct_unpack_tested"] = 1
            nondefault["direct_unpack"] = (f"{misc['direct_unpack']} (SABnzbd's own first-job disk test, run before the "
                                           f"clock: {speed:.0f} MB/s, threshold 100)")
            nondefault["cache_limit"] = "auto (SABnzbd picks 1/4 of RAM, at most 1G, on first start)"
            nondefault["pipelining_requests"] = "2 (default for a new server)"
        else:
            misc.update(cache_limit="1G", direct_unpack=1, direct_unpack_tested=1)
            pipe = int(os.environ.get("SAB_PIPELINING", "2"))
            server["pipelining_requests"] = pipe
            nondefault.update({
                "cache_limit": "1G (generous article cache; also the automatic value on this machine)",
                "direct_unpack": "1 (unpack while downloading)",
                "direct_unpack_tested": "1 (skips the one-off disk speed test inside the first job)",
                "pipelining_requests": f"{pipe} (Articles per request; default 2)",
            })
        extra = parse_kv(os.environ.get("SAB_EXTRA", ""))
        for k, v in extra.items():
            misc[k] = v
            nondefault[k] = f"{v} (SAB_EXTRA)"
        nondefault["server"] = f"{self.host}:{self.port} connections={self.conns} ssl={server['ssl']}"
        with open(ini, "w") as f:
            f.write("__version__ = 19\n__encoding__ = utf-8\n[misc]\n")
            for k, v in misc.items():
                f.write(f"{k} = {v}\n")
        r["settings"] = nondefault

        self.spawn([SAB_PYTHON, "-OO", os.path.join(SAB_SRC, "SABnzbd.py"), "-f", ini,
                    "-s", f"127.0.0.1:{self.ui_port}", "-b0", "-l1"])
        logfile = os.path.join(self.state, "logs", "sabnzbd.log")
        tail = LogTail(logfile)
        tail.start()

        # ready?
        end = time.monotonic() + 90
        while True:
            if self.proc.poll() is not None:
                raise RuntimeError("SABnzbd exited during startup, see _bench/console.log")
            try:
                r["version"] = self.sab_api(mode="version", timeout=2)["version"]
                break
            except Exception:  # noqa
                if time.monotonic() > end:
                    raise RuntimeError("SABnzbd API did not come up")
                time.sleep(0.1)
        while not (key := self.sab_key(ini)):
            if self.proc.poll() is not None:
                raise RuntimeError("SABnzbd exited during startup, see _bench/console.log")
            if time.monotonic() > end:
                raise RuntimeError("SABnzbd did not save an API key to its ini")
            time.sleep(0.1)
        self.apikey = key
        res = self.sab_api(mode="set_config", section="servers", name="bench", **server)
        srv = (res.get("config", {}).get("servers") or [{}])[0]
        r["settings"]["pipelining_requests_effective"] = srv.get("pipelining_requests")
        cfg = self.sab_api(mode="get_config", section="misc")["config"]["misc"]
        r["settings_effective"] = {k: cfg.get(k) for k in (
            "cache_limit", "direct_unpack", "direct_write", "pre_check", "pause_on_post_processing",
            "bandwidth_max", "bandwidth_perc", "par2_threads", "receive_threads", "downloader_sleep_time",
            "direct_unpack_threads", "safe_postproc", "enable_recursive", "deobfuscate_final_filenames",
            "sfv_check", "script_dir", "pre_script")}
        wait_idle(self.proc.pid)
        i = tail.find(r"SABCTools module is using SIMD set")
        r["sabctools_simd"] = tail.lines[i][1].split("SIMD set:")[-1].strip() if i >= 0 else None
        for key, pat in (("sabctools_version", r"SABCTools module \(v([^)]+)\)"), ("sabctools_openssl_linked", r"linked to OpenSSL: (\w+)"),
                         ("python", r"Python-version = (\S+)"), ("storage_profile", r"Storage profile for .*?: (.*)$")):
            j = tail.find(pat)
            r[key] = re.search(pat, tail.lines[j][1]).group(1) if j >= 0 else None
        i = tail.find(r"SABCTools module .*version|sabctools.*version")
        tools = {"unrar": tool_version([find_unrar()], r"UNRAR [0-9.]+"),
                 "par2": "built into sabctools (par2cmdline-turbo code linked in; no external par2 binary is called)"}
        for ln in tail.lines:
            m = re.search(r"(UNRAR binary|unrar binary|7za? binary|7zz? binary|SABCTools|par2)[^:]*[:.]+.*", ln[1], re.I)
            if m and "binary" in ln[1]:
                tools.setdefault("startup_log", []).append(ln[1].split("::", 2)[-1])
        r["tools"] = tools
        r["notes"] = [f"sabctools {r.get('sabctools_version')} SIMD {r.get('sabctools_simd')}",
                      f"python {r.get('python')}", tools["unrar"], f"profile {r['profile']}"]

        self.sampler.in_window = True
        self.sampler.window_peak = 0
        cpu0 = proc_cpu(self.proc.pid)
        t0_epoch = time.time()
        t0 = time.monotonic()
        res = self.sab_api(mode="addlocalfile", name=self.nzb)
        t_accepted = time.monotonic()
        if not res.get("status") or not res.get("nzo_ids"):
            raise RuntimeError(f"SABnzbd refused the NZB: {res}")
        nzo_id = res["nzo_ids"][0]

        def check():
            h = self.sab_api(mode="history", limit=5, nzo_ids=nzo_id)
            for slot in h.get("history", {}).get("slots", []):
                # A job still in the post-processing queue can already read "Completed" here while
                # its folder is not renamed and it is not in the history database yet. Only the
                # database row carries the final path ("storage"), or a failure message.
                if slot.get("nzo_id") != nzo_id:
                    continue
                if slot.get("status") == "Completed" and slot.get("storage"):
                    return slot
                if slot.get("status") == "Failed" and (slot.get("storage") or slot.get("fail_message")) and in_db:
                    return slot
            return None

        slot, t_signal, how = None, None, None
        seen_lines = len(tail.lines)
        in_db = False
        hit_text = ""
        next_poll = t0 + 2.0
        while slot is None:
            now = time.monotonic()
            if now - t0 > TIMEOUT:
                r["status"] = "timeout"
                r["wall_seconds"] = round(now - t0, 3)
                return
            if self.proc.poll() is not None:
                raise RuntimeError("SABnzbd died during the job")
            n = len(tail.lines)
            if n > seen_lines:
                hit = None
                for i in range(seen_lines, n):
                    if re.search(r"\[database:\d+\] Added job .* to history", tail.lines[i][1]):
                        hit = tail.lines[i][0]
                        hit_text = tail.lines[i][1]
                seen_lines = n
                if hit is not None:
                    in_db = True
                    for _ in range(100):
                        slot = check()
                        if slot:
                            break
                        time.sleep(POLL)
                    if slot:
                        t_signal, how = hit, "log line 'Added job ... to history' (seen within 10 ms), confirmed by history API"
                        break
            if now >= next_poll:
                next_poll = now + 2.0
                slot = check()
                if slot:
                    t_signal, how = now, "history API poll (2 s)"
                    break
            time.sleep(POLL)

        ok = slot["status"] == "Completed"
        final = slot.get("storage") or ""
        stages = {"download_seconds": slot.get("download_time"), "postproc_seconds": slot.get("postproc_time"),
                  "stage_log": [{"name": s.get("name"), "actions": [re.sub(r"<[^>]+>", " ", a) for a in s.get("actions", [])]}
                                for s in slot.get("stage_log", [])]}
        marks = []
        rx = re.compile(r"Starting Post-Processing|Post-processing|Starting verification and repair|Running verification|"
                        r"Verification and repair finished|Running unpacker|Unpacked files|Finished unpack_magic|"
                        r"DirectUnpack|Direct Unpack|Par2|par2|repair|Repair|Quick|verif|Verif|Moving|Renam|Deobfus|"
                        r"Download .*finished|Ending job|Queue has finished|Connecting|Adding .*nzb|Job .* finished|"
                        r"assembl|Assembl|Decoding|unrar|Unrar|UNRAR")
        for t, ln in tail.lines:
            if t >= t0 and rx.search(ln):
                marks.append([round(t - t0, 3), ln.split("::", 2)[-1][:200]])
        prog_clock = None
        m = re.match(r"(\d{4}-\d\d-\d\d \d\d:\d\d:\d\d),(\d{3})", hit_text)
        if m:
            prog_clock = round(time.mktime(time.strptime(m.group(1), "%Y-%m-%d %H:%M:%S")) + int(m.group(2)) / 1000 - t0_epoch, 3)
        extra_out = {
            "completion_signal": how,
            "wall_seconds_accepted": round(t_accepted - t0, 3),
            "program_completed_epoch": slot.get("completed"),
            "wall_seconds_program_clock": prog_clock,
            "program_clock_note": "time stamp SABnzbd put on its own 'Added job ... to history' log line (ms), minus the "
                                  "submit time; its history 'completed' field only has 1 s resolution",
            "program_status": slot.get("status"), "fail_message": slot.get("fail_message"),
            "stages": stages, "final_path": final, "nzo_id": nzo_id, "job_bytes": slot.get("bytes"),
        }
        self.finish(t0, t0_epoch, t_signal, cpu0, ok, slot.get("status"), final, extra_out)
        with open(os.path.join(self.bench, "marks.json"), "w") as f:
            json.dump(marks, f, indent=0)
        r["log_marks_file"] = os.path.join(self.bench, "marks.json")
        ru = self.reap(lambda: self.sab_api(mode="shutdown", timeout=5))
        tail.stop = True
        self.account(ru)
        for src_, dst in ((logfile, "program.log"), (ini, "config.ini")):
            try:
                shutil.copy(src_, os.path.join(self.bench, dst))
            except OSError:
                pass

    def account(self, ru):
        r = self.result
        r["cpu_seconds_whole_process_life"] = round(ru.ru_utime + ru.ru_stime, 2)
        r["maxrss_single_process_mb"] = round(ru.ru_maxrss / 1024, 1)
        r["peak_rss_whole_life_mb"] = round(self.sampler.peak / 1048576, 1)
        r["accounting"] = ("cpu_seconds = user+sys of the program process (all threads) plus its reaped children "
                           "(unrar, 7z) between NZB submit and completion, from /proc/PID/stat; "
                           "cpu_seconds_whole_process_life = wait4() rusage, start to exit; "
                           "peak_rss_mb = largest summed RSS of the program's process tree, sampled every 50 ms "
                           "between submit and completion")

    # ---- NZBGet --------------------------------------------------------------------------
    def rpc(self, method, *params, timeout=30):
        body = json.dumps({"method": method, "params": list(params), "id": 1}).encode()
        req = urllib.request.Request(f"http://127.0.0.1:{self.ui_port}/jsonrpc", data=body,
                                     headers={"Content-Type": "application/json",
                                              "Authorization": "Basic " + base64.b64encode(b"bench:bench").decode()})
        with NO_PROXY.open(req, timeout=timeout) as resp:
            return json.loads(resp.read().decode("utf-8", "replace"))["result"]

    def nzbget_installer_tuning(self):
        """What linux/installer.sh (ConfigureLinux) of the official installer writes on this machine."""
        out = {}
        mem = {}
        with open("/proc/meminfo") as f:
            for ln in f:
                k, _, v = ln.partition(":")
                mem[k] = int(v.split()[0])
        free, cached = mem.get("MemFree", 0), mem.get("Cached", 0)
        total_mb = (free + cached) // 1024
        if total_mb > 250000 or free > 250000 or cached > 250000:
            out.update(ArticleCache="100", WriteBuffer="1024", ParBuffer="100", DirectRename="yes")
        elif total_mb > 25000 or free > 25000 or cached > 25000:
            out.update(WriteBuffer="256")
        bogo = 0
        with open("/proc/cpuinfo") as f:
            for ln in f:
                m = re.match(r"bogomips\s*:\s*([0-9]+)", ln, re.I)
                if m:
                    bogo += int(m.group(1))
        if bogo:
            if bogo < 4000:
                out.update(ParPauseQueue="yes", UnpackPauseQueue="yes", ScriptPauseQueue="yes")
            else:
                out.update(DirectUnpack="yes")
        return out, f"free+cached {total_mb} MB, {bogo} BogoMIPS"

    def run_nzbget(self):
        r = self.result
        template = os.path.join(NZBGET_SHARE, "webui", "nzbget.conf.template")
        if not os.path.exists(template):
            template = os.path.join(NZBGET_SHARE, "nzbget.conf")
        need(NZBGET_BIN=NZBGET_BIN, NZBGET_SHARE=template)
        self.ui_port = free_port()
        main = os.path.join(self.state, "nzbget")
        os.makedirs(main)
        unrar = find_unrar()
        sevenzip = os.path.join(NZBGET_SHARE, "7za")  # the one the official installer ships
        if not os.path.exists(sevenzip):
            sevenzip = shutil.which("7zz") or shutil.which("7z") or "7z"
        base = {  # environment, not tuning
            "MainDir": main, "DestDir": self.complete, "InterDir": self.incomplete,
            "WebDir": os.path.join(NZBGET_SHARE, "webui"),
            "ConfigTemplate": template,
            "ControlIP": "127.0.0.1", "ControlPort": str(self.ui_port),
            "ControlUsername": "bench", "ControlPassword": "bench",
            "Server1.Name": "bench", "Server1.Host": self.host, "Server1.Port": str(self.port),
            "Server1.Username": self.user, "Server1.Password": self.password,
            "Server1.Encryption": "yes" if NNTP_TLS else "no", "Server1.Connections": str(self.conns),
            "Server1.CertVerification": "none",
            "UnrarCmd": unrar, "SevenZipCmd": sevenzip,
            "OutputMode": "log", "UpdateCheck": "none", "WriteLog": "append",
        }
        nondefault = {"UpdateCheck": "none (no calls home during a run)", "OutputMode": "log (headless)",
                      "WriteLog": "append (default rotate; one stable log file for the driver to follow)",
                      "UnrarCmd": unrar, "SevenZipCmd": sevenzip,
                      "Server1": f"{self.host}:{self.port} Connections={self.conns} Encryption={base['Server1.Encryption']}"}
        tune = {}
        if FAIR_DEFAULTS:
            if os.environ.get("NZBGET_RAW_DEFAULTS", "") in ("", "0"):
                tune, why = self.nzbget_installer_tuning()
                for k, v in tune.items():
                    nondefault[k] = f"{v} (set automatically by NZBGet's Linux installer on this machine: {why})"
        else:
            tune = {
                "ArticleCache": "1024", "WriteBuffer": "1024", "DirectWrite": "yes",
                "DirectUnpack": "yes", "DirectRename": "yes", "ReorderFiles": "yes",
                "ParCheck": "auto", "ParQuick": "yes", "ParBuffer": "512", "ParThreads": "0",
                "ParPauseQueue": "no", "UnpackPauseQueue": "no", "ScriptPauseQueue": "no",
                "DownloadRate": "0", "Extensions": "",
            }
            why = {
                "ArticleCache": "1024 MB (default 0): generous article cache",
                "WriteBuffer": "1024 KB (default 0): the value the config file recommends",
                "DirectWrite": "yes (default)",
                "DirectUnpack": "yes (default no): unpack while downloading",
                "DirectRename": "yes (default no): recommended with DirectUnpack, renames obfuscated files during download",
                "ReorderFiles": "yes (default)",
                "ParCheck": "auto (default)", "ParQuick": "yes (default)",
                "ParBuffer": "512 MB (default 16): the config file suggests a few hundred MB for best repair speed",
                "ParThreads": "0 = all cores (default)",
                "ParPauseQueue": "no (default)", "UnpackPauseQueue": "no (default)", "ScriptPauseQueue": "no (default)",
                "DownloadRate": "0 = unlimited (default)", "Extensions": "none (default)",
            }
            nondefault.update(why)
        extra = parse_kv(os.environ.get("NZBGET_EXTRA", ""))
        for k, v in extra.items():
            tune[k] = v
            nondefault[k] = f"{v} (NZBGET_EXTRA)"
        settings = dict(base)
        settings.update(tune)
        r["settings"] = nondefault

        with open(template) as f:
            lines = f.read().splitlines()
        seen = set()
        for i, ln in enumerate(lines):
            m = re.match(r"^([A-Za-z0-9.]+)=", ln)
            if m and m.group(1) in settings:
                lines[i] = f"{m.group(1)}={settings[m.group(1)]}"
                seen.add(m.group(1))
        missing = set(settings) - seen
        if missing:
            raise RuntimeError(f"options not in the config template: {sorted(missing)}")
        conf = os.path.join(self.state, "nzbget.conf")
        with open(conf, "w") as f:
            f.write("\n".join(lines) + "\n")

        self.spawn([NZBGET_BIN, "-c", conf, "-s"])
        logfile = os.path.join(main, "nzbget.log")
        tail = LogTail(logfile)
        tail.start()
        end = time.monotonic() + 60
        while True:
            if self.proc.poll() is not None:
                raise RuntimeError("NZBGet exited during startup, see _bench/console.log")
            try:
                r["version"] = self.rpc("version", timeout=2)
                break
            except Exception:  # noqa
                if time.monotonic() > end:
                    raise RuntimeError("NZBGet RPC did not come up")
                time.sleep(0.1)
        conf_live = {o["Name"]: o["Value"] for o in self.rpc("config")}
        r["settings_effective"] = {k: conf_live.get(k) for k in (
            "ArticleCache", "WriteBuffer", "DirectWrite", "DirectUnpack", "DirectRename", "ReorderFiles",
            "ParCheck", "ParQuick", "ParBuffer", "ParThreads", "ParRepair", "ParScan", "ParRename", "RarRename",
            "CrcCheck", "PostStrategy", "ParPauseQueue", "UnpackPauseQueue", "DownloadRate", "Unpack",
            "UseTempUnpackDir", "UnpackCleanupDisk", "FlushQueue", "ArticleReadChunkSize", "Extensions",
            "Server1.Connections", "Server1.Encryption", "HealthCheck", "FileNaming", "AppendCategoryDir")}
        r["tools"] = {"unrar": tool_version([unrar], r"UNRAR [0-9.]+"),
                      "7z": tool_version([sevenzip], r"7-Zip[^:]*"),
                      "par2": "built in (NZBGet links its own par2cmdline-turbo fork; no external par2 binary is called)"}
        r["notes"] = [r["tools"]["unrar"], f"profile {r['profile']}"]
        wait_idle(self.proc.pid)

        with open(self.nzb, "rb") as f:
            content = base64.b64encode(f.read()).decode()
        name = os.path.basename(self.nzb)
        self.sampler.in_window = True
        self.sampler.window_peak = 0
        cpu0 = proc_cpu(self.proc.pid)
        t0_epoch = time.time()
        t0 = time.monotonic()
        nzbid = self.rpc("append", name, content, "", 0, False, False, "", 0, "SCORE", [])
        t_accepted = time.monotonic()
        if not isinstance(nzbid, int) or nzbid <= 0:
            raise RuntimeError(f"NZBGet refused the NZB: {nzbid}")

        def check():
            for h in self.rpc("history", False):
                if h.get("NZBID") == nzbid:
                    return h
            return None

        item, t_signal, how = None, None, None
        seen_lines = 0
        next_poll = t0 + 2.0
        while item is None:
            now = time.monotonic()
            if now - t0 > TIMEOUT:
                r["status"] = "timeout"
                r["wall_seconds"] = round(now - t0, 3)
                return
            if self.proc.poll() is not None:
                raise RuntimeError("NZBGet died during the job")
            n = len(tail.lines)
            if n > seen_lines:
                hit = any("added to history" in tail.lines[i][1] for i in range(seen_lines, n))
                t_hit = tail.lines[n - 1][0]
                seen_lines = n
                if hit:
                    for _ in range(100):     # the history entry is written just before the log line
                        item = check()
                        if item:
                            break
                        time.sleep(POLL)
                    if item:
                        t_signal, how = t_hit, "log line 'added to history' (seen within 10 ms), confirmed by history RPC"
                        break
            if now >= next_poll:
                next_poll = now + 2.0
                item = check()
                if item:
                    t_signal, how = now, "history RPC poll (2 s)"
                    break
            time.sleep(POLL)

        status = item.get("Status", "")
        ok = status.startswith("SUCCESS")
        final = item.get("FinalDir") or item.get("DestDir") or ""
        stages = {k: item.get(k) for k in (
            "DownloadTimeSec", "PostTotalTimeSec", "ParTimeSec", "RepairTimeSec", "UnpackTimeSec",
            "ParStatus", "UnpackStatus", "MoveStatus", "ExParStatus", "DeleteStatus", "Health", "CriticalHealth",
            "DownloadedSizeMB", "FileSizeMB", "FailedArticles", "TotalArticles", "SuccessArticles",
            "MinTime", "MaxTime", "HistoryTime")}
        marks = [[round(t - t0, 3), ln[:220]] for t, ln in tail.lines if t >= t0 and "\tDETAIL\t" not in ln]
        extra_out = {
            "completion_signal": how,
            "wall_seconds_accepted": round(t_accepted - t0, 3),
            "program_completed_epoch": item.get("HistoryTime"),
            "wall_seconds_program_clock": (item.get("HistoryTime") - t0_epoch) if item.get("HistoryTime") else None,
            "program_clock_note": "NZBGet HistoryTime has 1 s resolution (truncated)",
            "program_status": status, "stages": stages, "final_path": final, "nzbid": nzbid,
        }
        self.finish(t0, t0_epoch, t_signal, cpu0, ok, status, final, extra_out)
        with open(os.path.join(self.bench, "marks.json"), "w") as f:
            json.dump(marks, f, indent=0)
        r["log_marks_file"] = os.path.join(self.bench, "marks.json")
        ru = self.reap(lambda: self.rpc("shutdown", timeout=5))
        tail.stop = True
        self.account(ru)
        for src_, dst in ((logfile, "program.log"), (conf, "config.conf")):
            try:
                shutil.copy(src_, os.path.join(self.bench, dst))
            except OSError:
                pass


def main():
    if len(sys.argv) != 9 or sys.argv[1] not in ("sabnzbd", "nzbget"):
        print(__doc__, file=sys.stderr)
        sys.exit(2)
    run = Run(*sys.argv[1:])
    try:
        run.prepare_dirs()
        if run.program == "sabnzbd":
            run.run_sabnzbd()
        else:
            run.run_nzbget()
    except Exception as e:  # noqa
        import traceback
        traceback.print_exc()
        run.result["status"] = "error"
        run.result["status_detail"] = f"{type(e).__name__}: {e}"
    finally:
        run.kill()
    run.emit()
    run.cleanup()
    sys.exit(0 if run.result["status"] == "ok" else 1)


if __name__ == "__main__":
    main()
