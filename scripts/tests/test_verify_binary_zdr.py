import struct
import tempfile
import unittest
from pathlib import Path

from scripts.release.verify_binary_zdr import inspect_elf_static, verify_binary


def _make_minimal_elf64(with_pt_interp: bool) -> bytes:
    """Create a minimal valid ELF64 header + 1 program header for unit tests."""
    e_phoff = 64
    e_phentsize = 56
    e_phnum = 1
    hdr = bytearray(64)
    hdr[0:4] = b"\x7fELF"
    hdr[4] = 2  # ELFCLASS64
    hdr[5] = 1  # little-endian
    struct.pack_into("<Q", hdr, 32, e_phoff)
    struct.pack_into("<H", hdr, 54, e_phentsize)
    struct.pack_into("<H", hdr, 56, e_phnum)

    ph = bytearray(e_phentsize)
    p_type = 3 if with_pt_interp else 1  # PT_INTERP vs PT_LOAD
    struct.pack_into("<I", ph, 0, p_type)
    return bytes(hdr + ph)


class TestVerifyBinaryZDR(unittest.TestCase):
    def test_static_elf_clean_symbols_passes(self) -> None:
        with tempfile.TemporaryDirectory() as td:
            bin_path = Path(td) / "tee-router-linux-amd64"
            bin_path.write_bytes(_make_minimal_elf64(with_pt_interp=False))
            info = inspect_elf_static(bin_path)
            self.assertTrue(info["is_elf64"])
            self.assertTrue(info["is_static"])

            proof = verify_binary(
                binary_path=bin_path,
                binary_name="tee-router",
                require_static=True,
                symbols_override=["main.main", "net/http.(*Server).Serve", "crypto/hpke.NewRecipient"],
            )
            self.assertTrue(proof["passed"])
            self.assertEqual(proof["schema"], "malibu.binary-zdr-proof.v1")
            self.assertEqual(proof["violations"], [])

    def test_rejects_dynamic_elf_and_banned_symbols(self) -> None:
        with tempfile.TemporaryDirectory() as td:
            dyn_path = Path(td) / "dyn-worker"
            dyn_path.write_bytes(_make_minimal_elf64(with_pt_interp=True))
            proof = verify_binary(
                binary_path=dyn_path,
                binary_name="dyn-worker",
                require_static=True,
                symbols_override=["main.main", "database/sql.Open", "os/exec.Command"],
            )
            self.assertFalse(proof["passed"])
            self.assertEqual(len(proof["violations"]), 3)

    def test_default_policy_bans_persistence_entry_points(self) -> None:
        from scripts.release.verify_binary_zdr import DEFAULT_BANNED_SYMBOL_PREFIXES

        for sym in ("os.WriteFile", "os.Create", "os.Rename", "syscall.Creat", "os.MkdirAll"):
            self.assertTrue(any(sym.startswith(p) for p in DEFAULT_BANNED_SYMBOL_PREFIXES), sym)


if __name__ == "__main__":
    unittest.main()
