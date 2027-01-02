"""Bounded cell witness for the pinned Herdr ANSI blitter, not a VT emulator."""

import re

COLS, ROWS = 132, 38
MAX_BOX_COLS, MAX_BOX_ROWS = COLS * 80 // 100, ROWS * 75 // 100
LIMIT = 4096
WARNING = 'Shared tab: other viewers can also confirm'
MENU = '↑↓←→ Move   Enter Select   Esc Close'
SWAP = 'Swap with another automatic assignment?'
RESET = 'Type RESET, then Enter. Esc cancels.'
LOSS = 'All pins in this session will be removed.'
SWAP_WARNING = ('You get the requested badge (Pinned).', 'Other gets your current badge (Auto).', '',
                'y confirms; n, Enter or Esc cancels.')
# Pinned synthetic fixture only; these narrow symbols appear in its palette/chrome.
NARROW = frozenset('■▲◆▮●○◉·…←↑→↓↔✓×│─┌┐└┘├┤┬┴┼╭╮╰╯║═╔╗╚╝█▀▄▏▕')


class Unsupported(ValueError):
    """The observation cannot safely recover from an unsupported operation."""


class Screen:
    def __init__(self):
        self.clock = self.committed = 0
        self.pending = b''
        self.unknown = False
        self.sync = self.alt = self.wrap_pending = False
        self.wrap = True
        self._reset()

    def _reset(self):
        self.cells = [[' '] * COLS for _ in range(ROWS)]
        self.writes = [[0] * COLS for _ in range(ROWS)]
        self.row = self.col = 0
        self.wrap_pending = False

    @property
    def complete(self):
        return not (self.pending or self.sync or self.unknown)

    def invalidate(self):
        self.unknown = True
        self.pending = b''
        self._reset()

    def feed(self, chunk):
        if self.unknown:
            return
        data = self.pending + chunk
        self.pending = b''
        pos = 0
        try:
            while pos < len(data):
                end = self._consume(data, pos)
                if end is None:
                    if len(data) - pos > LIMIT:
                        raise Unsupported
                    self.pending = data[pos:]
                    return
                pos = end
        except (Unsupported, UnicodeError, ValueError):
            self.invalidate()

    def _consume(self, data, pos):
        byte = data[pos]
        if byte == 27:
            return self._escape(data, pos)
        if byte == 13:
            self._move(self.row, 0)
        elif byte == 10:
            self._move(self.row + 1, self.col)
        elif byte == 8:
            self._move(self.row, max(0, self.col - 1))
        elif 32 <= byte < 127:
            self._put(chr(byte))
        elif 194 <= byte <= 244:
            size = 2 if byte < 224 else 3 if byte < 240 else 4
            if pos + size > len(data):
                return None
            char = data[pos:pos + size].decode('utf-8')
            if char not in NARROW:
                raise Unsupported
            self._put(char)
            return pos + size
        else:
            raise Unsupported
        return pos + 1

    def _escape(self, data, pos):
        if pos + 1 == len(data):
            return None
        kind = data[pos + 1]
        end = pos + 2
        if kind == ord('['):
            while end < len(data) and 32 <= data[end] <= 63 and end - pos <= LIMIT:
                end += 1
            if end == len(data):
                return None
            if end - pos + 1 > LIMIT or not 64 <= data[end] <= 126:
                raise Unsupported
            self._csi(data[pos + 2:end].decode('ascii'), chr(data[end]))
            return end + 1
        if kind == ord(']'):
            while end < len(data) and end - pos < LIMIT:
                if data[end] in (7, 27):
                    if data[end] == 27 and end + 1 == len(data):
                        return None
                    term = 1 if data[end] == 7 else 2
                    if (term == 2 and data[end + 1] != 92) or end - pos + term > LIMIT:
                        raise Unsupported
                    payload = data[pos + 2:end]
                    query = payload in (b'8;;', b'10;?', b'11;?') or re.fullmatch(rb'4;[0-9]{1,3};\?', payload)
                    if not query and not (payload.startswith((b'0;', b'2;')) and
                                                  all(32 <= byte < 127 for byte in payload)):
                        raise Unsupported
                    return end + term
                end += 1
            if end == len(data):
                return None
        raise Unsupported

    def _move(self, row, col):
        if not (0 <= row < ROWS and 0 <= col < COLS):
            raise Unsupported
        self.row, self.col, self.wrap_pending = row, col, False

    def _put(self, char):
        if self.wrap_pending:
            self._move(self.row + 1, 0)
        if self.cells[self.row][self.col] != char:
            self.clock += 1
            self.cells[self.row][self.col] = char
            self.writes[self.row][self.col] = self.clock
        if self.col == COLS - 1:
            self.wrap_pending = self.wrap
        else:
            self.col += 1

    def _modes(self, text, enabled):
        for mode in text.split(';'):
            if mode == '2026':
                if self.sync == enabled:
                    raise Unsupported
                self.sync = enabled
                if not enabled:
                    self.committed = self.clock
            elif mode in ('47', '1047', '1049'):
                if self.alt == enabled or self.sync:
                    raise Unsupported
                self.alt = enabled
                self._reset()
                if not enabled:
                    raise Unsupported  # Previous surface is not modelled.
            elif mode == '7':
                self.wrap, self.wrap_pending = enabled, False
            elif mode not in ('1', '9', '25', '1000', '1002', '1003', '1004', '1005', '1006', '1015', '1016', '2004', '2031'):
                raise Unsupported

    def _csi(self, params, final):
        if final in 'hl' and params.startswith('?'):
            self._modes(params[1:], final == 'h')
            return
        if (params, final) in (('?1016$', 'p'), ('', 'c'), ('?996', 'n')):
            return  # Pinned startup capability queries; do not answer them.
        if (final == 'q' and re.fullmatch(r'[0-6]? ', params) or
                final == 'm' and re.fullmatch(r'>4;[012]', params) or
                final == 'u' and re.fullmatch(r'[?>=<][0-9;]*', params)):
            return  # The pinned host cursor/keyboard controls do not paint cells.
        if final == 'm' and re.fullmatch(r'[0-9;:]*', params):
            parts = iter(params.split(';'))
            for part in parts:
                if ':' in part:
                    if re.fullmatch(r'4:[0-5]', part):
                        continue
                    raise Unsupported
                code = int(part or '0')
                if code in (38, 48, 58):
                    count = {'2': 3, '5': 1}.get(next(parts, ''))
                    if count is None or any(not re.fullmatch(r'[0-9]{1,3}', next(parts, '')) for _ in range(count)):
                        raise Unsupported
                elif code not in (0, 1, 2, 3, 4, 5, 6, 7, 9, 22, 23, 24, 25, 27, 28, 29, 39, 49, 59) and not (
                    30 <= code <= 37 or 40 <= code <= 47 or 90 <= code <= 97 or 100 <= code <= 107
                ):  # Concealed or unmodelled attributes are not a witness.
                    raise Unsupported
            return
        if not re.fullmatch(r'[0-9]{0,3}(;[0-9]{0,3})?', params):
            raise Unsupported
        nums = [int(p or '0') for p in params.split(';')]
        n = nums[0] or 1
        if final in 'Hf':
            self._move(n - 1, (nums[1] or 1) - 1 if len(nums) == 2 else 0)
        elif len(nums) == 1 and final in 'ABCD':
            dr, dc = {'A': (-1, 0), 'B': (1, 0), 'C': (0, 1), 'D': (0, -1)}[final]
            self._move(self.row + n * dr, self.col + n * dc)
        elif len(nums) == 1 and final in 'JK' and nums[0] in (0, 1, 2):
            self._erase(final, nums[0])
        else:
            raise Unsupported

    def _erase(self, final, mode):
        self.wrap_pending = False
        pos = self.row * COLS + self.col
        start, stop = (0, COLS * ROWS) if final == 'J' else (self.row * COLS, (self.row + 1) * COLS)
        if mode == 0:
            start = pos
        elif mode == 1:
            stop = pos + 1
        for index in range(start, stop):
            row, col = divmod(index, COLS)
            self.cells[row][col] = ' '
            self.writes[row][col] = 0

    def _boxes(self, *, picker=True):
        if not self.complete:
            return
        rows = [''.join(row) for row in self.cells]
        for y, row in enumerate(rows[:-5]):
            border = r'┌─* ?Change Badge ?─*┐' if picker else r'┌[^┌┐]*┐'
            for frame in re.finditer(border, row):
                left, right = frame.start(), frame.end() - 1
                if not 55 <= right - left + 1 <= MAX_BOX_COLS:
                    continue
                for bottom in range(y + 1, min(ROWS, y + MAX_BOX_ROWS)):
                    if rows[bottom][left:right + 1] == '└' + '─' * (right - left - 1) + '┘':
                        if bottom - y - 1 >= 12 and all(rows[r][left] == rows[r][right] == '│' for r in range(y + 1, bottom)):
                            yield y + 1, left + 1, right, bottom
                        break
                    if rows[bottom][left] != '│' or rows[bottom][right] != '│':
                        break

    def modal(self):
        return any(self._boxes(picker=False))

    def ready(self, target, current, counts, detail, slot, mode, epoch, *, transition=None, typed=None):
        boxes = list(self._boxes())
        if len(boxes) != 1 or self.committed != self.clock or self.committed <= epoch:
            return False
        row, col, right, end = boxes[0]

        def line(y):
            return ''.join(self.cells[y][col:right]).rstrip(' ')

        def fresh(y, since, offset=0):
            start = col + offset
            return any(write > since for cell, write in zip(self.cells[y][start:right], self.writes[y][start:right], strict=True)
                       if cell != ' ')

        evidence_epoch = transition if mode == 'list' and transition is not None else epoch
        if ([line(row), line(row + 1)] != [f'{target} · {current}', WARNING]
                or not any(write > evidence_epoch for write in self.writes[row][col:col + len(target)])
                or not fresh(row + 1, epoch)):
            return False
        body = [line(y) for y in range(row + 2, end)]
        mode_row = row + 2
        if mode == 'list':
            if body.count(MENU) != 1 or any(text in body for text in (SWAP, RESET, LOSS)):
                return False
            footer = body.index(MENU)
            # This fixture has two graphical owners and one free numeric row.
            if (footer != 8 or body[4].strip() != '33' or body[5] != detail
                    or body[6] not in ('    [ Unpin current badge ]', '    [ Unpin current badge ] (disabled)')
                    or body[7] != '    [ Reset session badges… ]'):
                return False
            selected = []
            for i, glyph in enumerate('■▲◆▮'):
                if i >= footer:
                    return False
                marks = list(re.finditer(r'\[?[' + glyph + r']\]?', body[i]))
                if len(marks) != 8 or re.sub(r'[ ' + glyph + r'\[\]]', '', body[i]):
                    return False
                if body[i].count('[') != body[i].count(']'):
                    return False
                for j, mark in enumerate(marks):
                    if mark[0] == f'[{glyph}]':
                        selected.append((i * 8 + j + 1, i, mark.start()))
            if (len(selected) != 1 or selected[0][0] != slot or any(body[footer + 1:])
                    or any(re.search(r'\[[■▲◆▮0-9]+\]|^  > \[ ', text) for text in body[4:footer])):
                return False
            _, selected_row, start = selected[0]
            stamp = self.writes[mode_row + selected_row][col + start:col + start + 3]
            if max(stamp) <= evidence_epoch or not fresh(mode_row + 5, evidence_epoch):
                return False
            mode_row += footer
        elif mode == 'swap':
            if (len(body) < 9 or body[0] != SWAP or not body[1].startswith('Other: ')
                    or body[2:4] != ['', 'Current: ' + current] or not body[4].startswith('Requested: ')
                    or tuple(body[5:9]) != SWAP_WARNING or any(body[9:])):
                return False
        elif mode == 'reset':
            if (body[:6] != ['Reset all badges in this session?', counts, '', LOSS, '', RESET]
                    or len(body) < 8 or body[6] != 'Allocation: random'
                    or body[7] != ('> ' + (typed or '')).rstrip() or any(body[8:])):
                return False
            if typed is not None:
                mode_row += 7
        else:
            return False
        return fresh(mode_row, epoch if transition is None else transition, 2 if typed else 0)
