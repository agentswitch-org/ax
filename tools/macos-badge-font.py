#!/usr/bin/env python3
"""Build local AgentSwitch Badge faces from installed fonts. Never installs a face or edits a profile.

python3 -m pip install fonttools skia-pathops   # in a disposable venv
python3 tools/macos-badge-font.py --output dist/AgentSwitch-Badge
"""
import argparse
from pathlib import Path

import pathops
from fontTools.pens.ttGlyphPen import TTGlyphPen
from fontTools.ttLib import TTCollection, TTFont


FAMILY = 'AgentSwitch Badge Mono'
FIRST = 0x10ED20
DEFAULT_SCALE = 1.56


def badge(font, source, upem, scale_factor=DEFAULT_SCALE):
    # Keep the source artwork, scale it around the optical line center, and
    # center its ink (not the source advance) across the requested group of
    # terminal cells.
    cell = font['hmtx']['space'][0]
    font_upem = font['head'].unitsPerEm
    x0, y0, x1, y1 = source.bounds
    ratio = font_upem / upem
    scale = scale_factor * ratio
    target_cy = 0.34 * font_upem
    dy = target_cy - scale * (y1 + y0) / 2
    code = FIRST
    for count in (2, 3):
        dx = (cell * count - scale * (x0 + x1)) / 2
        for i in range(count):
            ink = source.transform(scale, 0, 0, scale, dx - i * cell, dy)
            box = pathops.Path()
            box.moveTo(0, -font_upem); box.lineTo(cell, -font_upem)
            box.lineTo(cell, font_upem * 2); box.lineTo(0, font_upem * 2); box.close()
            piece = pathops.op(ink, box, pathops.PathOp.INTERSECTION)
            pen = TTGlyphPen(None)
            piece.draw(pen)
            name = f'axBadge{code:X}'
            glyph = pen.glyph()
            font['glyf'][name] = glyph
            glyph.recalcBounds(font['glyf'])
            font['hmtx'][name] = (cell, glyph.xMin if glyph.numberOfContours else 0)
            for table in font['cmap'].tables:
                if table.isUnicode() and table.format == 12:
                    if code in table.cmap and table.cmap[code] != name:
                        raise ValueError('AgentSwitch badge codepoint already in use')
                    table.cmap[code] = name
            code += 1


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--base-dir', type=Path, default=Path.home() / 'Library/Fonts')
    parser.add_argument('--output', type=Path, required=True)
    parser.add_argument('--scale', type=float, default=DEFAULT_SCALE,
                        help=f'glyph scale multiplier relative to Menlo U+2620 (default: {DEFAULT_SCALE})')
    args = parser.parse_args()
    args.output.mkdir(parents=True, exist_ok=True)
    menlo = next(f for f in TTCollection('/System/Library/Fonts/Menlo.ttc').fonts
                 if f['name'].getDebugName(6) == 'Menlo-Bold')
    source = pathops.Path()
    menlo.getGlyphSet()[menlo.getBestCmap()[0x2620]].draw(source.getPen())
    for style in ('Regular', 'Bold', 'Italic', 'BoldItalic'):
        base = args.base_dir / f'JetBrainsMonoNerdFont-{style}.ttf'
        with TTFont(base) as font:
            badge(font, source, menlo['head'].unitsPerEm, args.scale)
            style_name = style.replace('BoldItalic', 'Bold Italic')
            ps = 'AXBadgeMono-' + style
            ids = {1: FAMILY, 2: style_name, 3: f'{ps}-{args.scale:.2f}', 4: FAMILY + ' ' + style_name,
                   6: ps, 16: FAMILY, 17: style_name, 21: FAMILY, 22: style_name}
            for entry in font['name'].names:
                if entry.nameID in ids:
                    entry.string = ids[entry.nameID].encode(entry.getEncoding())
            output = args.output / (ps + '.ttf')
            font.save(output)
            print(output)


if __name__ == '__main__':
    main()
