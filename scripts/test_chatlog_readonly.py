import unittest
from unittest.mock import patch

import chatlog_readonly as gateway


class GatewayTest(unittest.TestCase):
    def setUp(self):
        self.config = {"addr": "100.64.0.1:5030", "allow_peer": "100.64.0.2"}
        self.cmd = gateway.command(self.config)

    def test_only_single_peer_gateway(self):
        self.assertEqual(self.cmd, [str(gateway.GATEWAY), "--addr", self.config["addr"],
                                    "--allow-peer", self.config["allow_peer"]])
        for change in ({"addr": "0.0.0.0:5030"}, {"addr": "127.0.0.1:5030"},
                       {"addr": "100.64.0.1:5031"}, {"allow_peer": "100.64.0.1"},
                       {"allow_peer": ""}, {"allow_peer": "100.64.0.0/10"}):
            with self.subTest(change=change), self.assertRaises(ValueError):
                gateway.command({**self.config, **change})

    @patch.object(gateway.os, "kill")
    @patch.object(gateway, "output", return_value="bin/chatlog")
    def test_reused_backend_pid_is_never_signalled(self, output, kill):
        with self.assertRaises(RuntimeError):
            gateway.stop(123, self.cmd)
        kill.assert_not_called()

    @patch.object(gateway, "PID_FILE")
    @patch.object(gateway, "listeners", return_value={345})
    @patch.object(gateway, "matches", return_value=False)
    def test_conflicting_listener(self, matches, listeners, pid_file):
        pid_file.read_text.return_value = "123"
        with self.assertRaises(RuntimeError):
            gateway.gateway_pid(self.cmd)

    @patch.object(gateway, "gateway_pid", return_value=123)
    @patch.object(gateway, "backend_ready", return_value=True)
    @patch.object(gateway, "start")
    @patch.object(gateway, "stop")
    def test_start_is_idempotent(self, stop, start, ready, pid):
        self.assertEqual(gateway.manage("start", self.cmd), 0)
        stop.assert_not_called()
        start.assert_not_called()

    @patch.object(gateway, "gateway_pid", return_value=123)
    @patch.object(gateway, "backend_ready", return_value=False)
    @patch.object(gateway, "stop")
    def test_restart_preserves_gateway_when_backend_is_down(self, stop, ready, pid):
        with self.assertRaises(RuntimeError):
            gateway.manage("restart", self.cmd)
        stop.assert_not_called()


if __name__ == "__main__":
    unittest.main()
