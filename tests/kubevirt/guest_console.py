#!/usr/bin/env python3
# SPDX-License-Identifier: Apache-2.0
"""Run shell commands inside a KubeVirt guest through the serial console.

This is the canonical in-guest verifier for the KubuSAN VM tests
(tests/t/vm-*.sh, driven through tests/kubevirt/lib.sh). It drives
`virtctl console` with pexpect: the serial console works with minimal
storage-test guests (default: the classic cirros containerdisk) that
offer neither SSH key injection nor the qemu-guest-agent daemon, and it
verifies the exit status of every command through an echoed end marker,
so command output is never truncated or mis-ordered.

Default credentials are the cirros containerdisk ones (cirros/gocubsgo);
that image has NOPASSWD sudo, so commands needing root privileges are
passed as "sudo ..." strings.

usage: guest_console.py [options] -- VMI CMD [CMD ...]

  -n, --namespace NS   namespace of the VMI (default: $KUBUSAN_VM_NAMESPACE,
                       else kubusan-vm-test)
      --user USER      console login user (default: $KSAN_VM_CONSOLE_USER,
                       else cirros)
      --password PASS  console password (default: $KSAN_VM_CONSOLE_PASSWORD,
                       else gocubsgo)
      --timeout SEC    per-command expect timeout (default: 180)
      --strict         exit 1 if any command returned a non-zero exit code
      --out            print only the stdout of the LAST command (no ###
                       transcript) and imply --strict

exit codes:
  0  success (in --strict/--out mode: every command exited 0)
  1  a command returned a non-zero exit code (--strict/--out mode)
  2  console session failure (no login prompt, console lost, timeout)
"""

import argparse
import os
import sys

try:
    import pexpect
except ImportError:
    # Importable without pexpect so the pure parsing helpers can be
    # unit-tested (tests/kubevirt/test_guest_console.py); main() turns
    # this into the previous "requires python3-pexpect" exit.
    pexpect = None


# Marker protocol used by run_commands. The BEGIN marker's *output* is
# the output boundary; the END marker carries the exit status.
# Constants so sender and parser cannot drift apart (F7: the parser
# searched "__B_<tag>__" with two trailing underscores while the
# sender printf-emits one - the boundary was never found, and the
# fallback could not survive 80-column echo wraps of long commands).
def begin_marker(tag, trailing=1):
    return f"__B_{tag}_{'_' * (trailing - 1)}"


def end_marker_pattern(tag):
    return rf"__E_{tag}_(\d+)\s"


def sent_command(cmd, tag):
    """The exact line run_commands types.

    The printf split keeps the tag digits out of the marker literals
    in the echoed command line, so neither the begin marker nor the
    end marker regex can ever match the echo itself. Single source of
    truth for sender, parser and tests.
    """
    return (f"echo $(printf '__B_%s_' {tag}); {cmd}; "
            f"echo $(printf '__E_%s_' {tag})$?")


def extract_output(text, tag, cmd):
    """Return the command's own output from a console capture.

    `text` is everything between the previous command's end marker and
    this command's end marker: the terminal echo of the line we typed
    (a long line arrives SPLIT across lines - the tty hard-wraps at 80
    columns, mid-token included, so "the first line" is not "the
    echo"), the begin marker's output line, and the command's output.

    The begin marker's output is the boundary; the search takes the
    LAST occurrence (rfind), so wrapped echo fragments - which can
    never contain the tag adjacent to the marker text, thanks to the
    printf split in sent_command - can neither shadow nor truncate it.
    Both trailing-underscore counts are accepted so a sender/parser
    form change cannot silently disable the boundary again (F7).

    Fallback (begin marker output missing, e.g. the console hiccuped
    mid-command): explicit echo removal. The tty echoes the sent line
    verbatim apart from the hard-wrap line breaks, so match it
    against the leading text ignoring \\r/\\n insertions and drop it.
    On divergence (echo lost or corrupt) the text passes through
    unchanged - best effort by design, the marker path above is what
    makes long commands deterministic.
    """
    for marker in (begin_marker(tag, 2), begin_marker(tag, 1)):
        begin = text.rfind(marker)
        if begin != -1:
            return text[begin + len(marker):]

    sent = sent_command(cmd, tag)
    si = 0
    i = 0
    while i < len(text) and si < len(sent):
        c = text[i]
        if c in "\r\n":
            i += 1
        elif c == sent[si]:
            i += 1
            si += 1
        else:
            break
    if si == len(sent):
        while i < len(text) and text[i] in "\r\n":
            i += 1
        return text[i:]
    return text


def parse_args(argv):
    parser = argparse.ArgumentParser(
        description=__doc__,
        formatter_class=argparse.RawDescriptionHelpFormatter)
    parser.add_argument(
        "-n", "--namespace",
        default=os.environ.get("KUBUSAN_VM_NAMESPACE", "kubusan-vm-test"))
    parser.add_argument(
        "--user", default=os.environ.get("KSAN_VM_CONSOLE_USER", "cirros"))
    parser.add_argument(
        "--password",
        default=os.environ.get("KSAN_VM_CONSOLE_PASSWORD", "gocubsgo"))
    parser.add_argument("--timeout", type=float, default=180.0)
    mode = parser.add_mutually_exclusive_group()
    mode.add_argument("--strict", action="store_true",
                      help="exit 1 if any command returns non-zero")
    mode.add_argument("--out", action="store_true",
                      help="print only the last command's stdout "
                           "(implies --strict)")
    parser.add_argument("vmi")
    parser.add_argument("cmds", nargs="+")
    return parser.parse_args(argv)


def open_session(vmi, args):
    """Attach to the serial console and get a usable shell prompt."""
    child = pexpect.spawn(
        "virtctl", ["console", vmi, "-n", args.namespace],
        env=os.environ, encoding="utf-8", timeout=30, dimensions=(40, 80))

    # Wake the console: cirros-family images autologin nowhere, so expect
    # a login prompt or an already-open shell, retrying until the serial
    # line settles.
    matched = 3
    for _ in range(8):
        child.sendline("")
        matched = child.expect(
            [r"(?i)login:", r"[$#] $", pexpect.TIMEOUT, pexpect.EOF])
        if matched < 2:
            break
    if matched == 0:
        child.sendline(args.user)
        child.expect(r"(?i)password:", timeout=30)
        child.sendline(args.password)
        child.expect(r"[$#] $", timeout=args.timeout)
    elif matched >= 2:
        print("!! no console prompt (session timeout or lost)",
              file=sys.stderr)
        child.close(force=True)
        sys.exit(2)
    return child


def run_commands(child, args):
    """Run every command, returning [(cmd, rc, stdout), ...]."""
    results = []
    for n, cmd in enumerate(args.cmds):
        tag = 70000 + n
        # printf keeps the tag digits out of the marker literals in the
        # echoed command line, so neither the begin marker nor the end
        # marker regex can ever match the echo itself. The begin
        # marker's *output* is the output boundary (extract_output);
        # the emitted form is begin_marker(tag) - single source with
        # the parser (F7).
        child.sendline(
            f"echo $(printf '__B_%s_' {tag}); {cmd}; "
            f"echo $(printf '__E_%s_' {tag})$?")
        try:
            child.expect(end_marker_pattern(tag), timeout=args.timeout)
        except (pexpect.TIMEOUT, pexpect.EOF):
            print(f"!! console lost while waiting for command: {cmd}",
                  file=sys.stderr)
            child.close(force=True)
            sys.exit(2)
        rc = int(child.match.group(1))
        text = extract_output(child.before, tag, cmd)
        results.append((cmd, rc, text.strip("\r\n")))
    return results


def main():
    if pexpect is None:
        print("guest_console.py requires python3-pexpect", file=sys.stderr)
        sys.exit(2)
    args = parse_args(sys.argv[1:])
    child = open_session(args.vmi, args)
    results = run_commands(child, args)
    child.close(force=True)

    if args.out:
        sys.stdout.write(results[-1][2].replace("\r", "") + "\n")
    else:
        for cmd, rc, out in results:
            print(f"### cmd: {cmd}\n### rc={rc}\n{out}\n", flush=True)

    if (args.strict or args.out) and any(rc != 0 for _, rc, _ in results):
        sys.exit(1)


if __name__ == "__main__":
    main()
