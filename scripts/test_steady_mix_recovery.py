"""Exercise ownership and interruption failures without sending real signals."""

from pathlib import Path
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import Mock, patch

import steady_recovery as recovery


class BackendOwnershipTests(unittest.TestCase):
    def setUp(self):
        temporary = tempfile.TemporaryDirectory()
        self.addCleanup(temporary.cleanup)
        self.root = Path(temporary.name).resolve()
        self.backend = self.root / "gopls"
        self.backend.touch()
        self.daemon = Mock(pid=31)
        self.daemon.poll.return_value = None
        self.reader = Mock()
        self.reader.children.return_value = [45]
        self.reader.executable.return_value = str(self.backend)
        self.reader.usage.return_value = SimpleNamespace(start=1111)

    def test_require_exactly_one_child_and_both_bindings(self):
        def identity():
            return recovery.backend_identity(self.daemon, self.backend, self.reader)

        self.assertEqual(identity(), (45, 1111))
        for children in (None, [], [45, 46]):
            self.reader.children.return_value = children
            with self.subTest(children=children), self.assertRaises(recovery.Unobservable):
                identity()
        self.reader.children.return_value = [45]
        other = self.root / "other" / "gopls"
        other.parent.mkdir()
        other.touch()
        self.reader.executable.return_value = str(other)
        with self.assertRaises(recovery.Unobservable):
            identity()
        self.reader.executable.return_value = str(self.backend)
        self.reader.usage.side_effect = [SimpleNamespace(start=1111), SimpleNamespace(start=2222)]
        with self.assertRaises(recovery.Unobservable):
            identity()
        self.daemon.poll.return_value = 0
        with self.assertRaises(recovery.Unobservable):
            identity()

    def test_reused_pid_or_changed_parent_cannot_receive_a_signal(self):
        for identity in ((45, 2222), (46, 1111)):
            with self.subTest(identity=identity), patch.object(recovery.os, "kill") as send:
                with self.assertRaises(recovery.Unobservable):
                    recovery.interrupt_backend(self.daemon, self.backend, self.reader, identity)
                send.assert_not_called()

    def test_linux_uses_the_pinned_descriptor_and_closes_it_on_mismatch(self):
        with patch.object(recovery, "os") as system, patch.object(recovery, "signal") as signal, \
                patch.object(recovery, "backend_identity", return_value=(45, 1111)):
            system.pidfd_open.return_value = 17
            with self.assertRaises(recovery.Unobservable):
                recovery.interrupt_backend(self.daemon, self.backend, None, (45, 2222))
            signal.pidfd_send_signal.assert_not_called()
            system.close.assert_called_once_with(17)
            recovery.interrupt_backend(self.daemon, self.backend, None, (45, 1111))
            signal.pidfd_send_signal.assert_called_once_with(17, signal.SIGKILL)
            self.assertEqual(system.close.call_count, 2)
            system.kill.assert_not_called()

    def test_native_kill_must_replace_its_backend_without_restarting_the_broker(self):
        args = SimpleNamespace(fault="engine-kill", engine=False, backend=self.backend)
        with patch.object(recovery, "interrupt_backend", return_value=123) as send, \
                patch.object(recovery.request_path, "serve") as serve:
            with self.assertRaisesRegex(RuntimeError, "was not replaced"):
                with recovery.interrupt(args, self.daemon, self.root, {}, None, self.reader) as (live, started):
                    self.assertIs(live, self.daemon)
                    self.assertEqual(started, 123)
            send.assert_called_once()
            serve.assert_not_called()
            self.daemon.kill.assert_not_called()

    def test_failed_graceful_stop_never_counts_as_a_restart(self):
        args = SimpleNamespace(fault="restart", engine=True, timeout=1)
        self.daemon.wait.return_value = 1
        with patch.object(recovery, "socket_identity", return_value=(1, 2, 3)), \
                patch.object(recovery.request_path, "control"), patch.object(recovery.request_path, "serve") as serve:
            with self.assertRaisesRegex(RuntimeError, "exited unexpectedly"):
                with recovery.interrupt(args, self.daemon, self.root, {}, None, self.reader):
                    self.fail("unexpected recovery")
            serve.assert_not_called()
            self.daemon.kill.assert_not_called()
