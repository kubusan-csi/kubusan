#!/usr/bin/env python3
# SPDX-License-Identifier: Apache-2.0
"""Unit tests for guest_console.py's output parsing.

Regression pin for F7 (v0.17.0-beta ocp4bm UAT): the begin-marker
boundary was searched as "__B_<tag>__" while the sender printf-emits
"__B_<tag>_" - the boundary was never found and the echo-drop fallback
failed on the 80-column wrap of long commands, leaving echo fragments
in the captured output (vm-migration-zero-eio's "^w[0-9]+$" asserts
could never pass). These tests drive extract_output with synthetic
console captures; the functional ocp4bm validation of the whole
harness is the assessment suite's job.

Run: python3 -m unittest discover -s tests/kubevirt
"""

import os
import sys
import unittest

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))

import guest_console  # noqa: E402


def wrap80(text):
    """Terminal echo: hard line breaks at 80 columns, CRLF endings."""
    return "\r\n".join(
        text[i:i + 80] for i in range(0, len(text), 80)) + "\r\n"


def sent_line(cmd, tag):
    """The exact line run_commands types (echoed back by the tty)."""
    return (f"echo $(printf '__B_%s_' {tag}); {cmd}; "
            f"echo $(printf '__E_%s_' {tag})$?")


LONG_CMD = (
    "pkill -f writer.mode 2> /dev/null; nohup sh -c "
    "'i=0; o=$( cat $HOME/writer.mode ); while [ ! -e $HOME/writer.stop ]; "
    "do i=$(( i + 1 )); s=$( date +%s ); if dd if=/dev/zero "
    "of=$HOME/writer.bin bs=64k count=1 seek=$(( i % 512 )) $o "
    "2> $HOME/dd.err; then echo \"w$i ok t=$s\"; else echo \"w$i ERR\"; fi; "
    "sleep 1; done' > $HOME/writer.log 2>&1 & echo writer-launched"
)


class ExtractOutputTest(unittest.TestCase):

    def check(self, text, tag, cmd, want, msg=""):
        got = guest_console.extract_output(text, tag, cmd)
        self.assertEqual(got, want, msg)

    def test_short_command_with_begin_marker(self):
        tag = 70000
        text = (sent_line("ls", tag) + "\r\n"
                + f"__B_{tag}_\r\n"
                + "file1\r\nfile2\r\n")
        self.check(text, tag, "ls", "\r\nfile1\r\nfile2\r\n")

    def test_long_wrapped_command_with_begin_marker(self):
        # The F7 case: the echoed line wraps at 80 columns and the
        # output boundary is the marker line AFTER the last fragment.
        tag = 70000
        text = (wrap80(sent_line(LONG_CMD, tag))
                + f"__B_{tag}_\r\n"
                + "writer-launched\r\n")
        self.check(text, tag, LONG_CMD, "\r\nwriter-launched\r\n",
                   "wrapped echo fragments must not leak into the output")

    def test_marker_forms_both_accepted(self):
        tag = 70003
        for trailing, marker in ((1, "__B_70003_"), (2, "__B_70003__")):
            with self.subTest(trailing=trailing):
                text = (wrap80(sent_line(LONG_CMD, tag))
                        + marker + "\r\n" + "w9\r\n")
                self.check(text, tag, LONG_CMD, "\r\nw9\r\n")

    def test_rfind_takes_the_last_marker(self):
        # The boundary is the LAST begin-marker occurrence (the echoed
        # command can never contain the tag adjacent to the marker
        # text, but an earlier capture must not truncate the output).
        tag = 70001
        text = (f"__B_{tag}_\r\nstale-before\r\n"
                + wrap80(sent_line("echo hi", tag))
                + f"__B_{tag}_\r\nhi\r\n")
        self.check(text, tag, "echo hi", "\r\nhi\r\n")

    def test_fallback_wrapped_echo_without_marker(self):
        # No begin marker (console hiccup): drop every leading line of
        # the wrapped echo, i.e. everything through the line ending
        # the typed command's printf '__E_' expression.
        tag = 70002
        text = (wrap80(sent_line(LONG_CMD, tag)) + "w9\r\n")
        self.check(text, tag, LONG_CMD, "w9\r\n")

    def test_fallback_single_intact_echo_line(self):
        tag = 70004
        text = (sent_line("tail -n 1 writer.log", tag) + "\r\n" + "w9\r\n")
        self.check(text, tag, "tail -n 1 writer.log", "w9\r\n")

    def test_no_echo_no_marker_passthrough(self):
        tag = 70005
        self.check("w9\r\n", tag, "whatever", "w9\r\n")


class MarkerProtocolTest(unittest.TestCase):
    """The sender and the parser cannot drift apart again: the begin
    marker the sender's printf emits must be exactly begin_marker(tag),
    and the printf-split must keep the tag away from the marker
    literals so the echo of the typed line can never match either
    boundary."""

    def test_sender_marker_matches_parser_constant(self):
        tag = 70000
        # printf '__B_%s_' 70000 emits:
        emitted = ("__B_%s_" % tag)
        self.assertEqual(emitted, guest_console.begin_marker(tag))
        self.assertNotIn(emitted, sent_line("true", tag))
        self.assertNotIn(guest_console.begin_marker(tag, 2),
                         sent_line("true", tag))

    def test_end_pattern_does_not_match_echo(self):
        import re
        tag = 70000
        pattern = re.compile(guest_console.end_marker_pattern(tag))
        self.assertIsNone(pattern.search(sent_line("true", tag)))
        self.assertIsNotNone(pattern.search(f"__E_{tag}_0\r\n$ "))


if __name__ == "__main__":
    unittest.main()
