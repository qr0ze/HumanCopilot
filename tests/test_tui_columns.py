"""Terminal text is laid out by columns: wide characters take two."""
from pathlib import Path
import sys
import textwrap
import unittest

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))
import tui

MIXED = ("サーバーを再起動してから、設定画面で「保存」を押してください。"
         "Then open https://example.test/a/long/path and 확인 状态 ✅")

class Screen:
    """Rows of cells. Writing past the right edge is the bug under test."""
    def __init__(self, h, w):
        self.h, self.w, self.rows, self.cursor = h, w, {}, None
    def getmaxyx(self):
        return self.h, self.w
    def addstr(self, y, x, text, attr=0):
        assert x + tui.cols(text) <= self.w, f"row {y} overflows: {text!r}"
        self.rows[y] = text
    def move(self, y, x):
        assert x < self.w
        self.cursor = (y, x)

class ColumnTests(unittest.TestCase):
    def test_widths(self):
        for text, width in (("abc", 3), ("保存", 4), ("저장", 4), ("✅", 2),
                            ("e\u0301", 1), ("ｶﾅ", 2), ("é ─", 3)):
            self.assertEqual(tui.cols(text), width, text)
    def test_trunc_and_put_stay_inside_the_width(self):
        for width in range(0, 40):
            self.assertLessEqual(tui.cols(tui.trunc(MIXED, width)), width)
        screen = Screen(3, 21)
        tui.put(screen, 1, 4, MIXED)
        self.assertTrue(MIXED.startswith(screen.rows[1]))
    def test_wrap_keeps_every_character_inside_the_width(self):
        for width in range(4, 60):
            lines = tui.wrap(MIXED, width, subsequent_indent="  ")
            self.assertLessEqual(max(map(tui.cols, lines)), width)
            self.assertEqual("".join(lines).replace(" ", ""), MIXED.replace(" ", ""))
            if width > 10:
                self.assertFalse([ln for ln in lines if ln.strip()[0] in "。、」"])
    def test_plain_text_wraps_as_before(self):
        text = "Open the long-named panel — then press Save and wait for it. " * 4
        for width in (8, 20, 57):
            self.assertEqual(tui.wrap(text, width), textwrap.wrap(text, width))
    def test_table_borders_line_up(self):
        table = "| 項目 | value |\n|---|---:|\n| 名前 | 東京都千代田区 |\n| ok | yes |"
        for width in (60, 24):
            widths = {tui.cols(line) for line, _ in tui.md_lines(table, width)}
            self.assertEqual(len(widths), 1, widths)
            self.assertLessEqual(widths.pop(), width)
    def test_editor_cursor_sits_after_wide_text(self):
        editor, screen = tui.MultiLine(), Screen(4, 20)
        for ch in "保存 ok":
            editor.key("ch", ch)
        editor.draw(screen, 1, 2, 2, 16)
        self.assertEqual(screen.cursor, (1, 2 + 7))
        for ch in "設定画面を開く":
            editor.key("ch", ch)
        editor.draw(screen, 1, 2, 2, 16)
        self.assertEqual(screen.cursor, (1, 2 + 15))
        self.assertTrue(screen.rows[1].endswith("開く"))

if __name__ == "__main__":
    unittest.main()
