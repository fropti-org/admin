"""Refresh production CSS from the HTML mockup's product styles."""

from pathlib import Path

root = Path(__file__).resolve().parents[2]
mockup = (root / 'docs/fropti-admin-mockups.html').read_text(encoding='utf-8')
embedded = mockup.split('<style>', 1)[1].split('/* ==========================================================================\n', 1)[0]
product = '/* 1. Design tokens' + mockup.split('/* 1. Design tokens', 1)[1].split('</style>', 1)[0]
before, mobile = product.split('/* 5. Media overrides', 1)
responsive = mobile[mobile.index('@container screen'):mobile.index('/* ==== user dropdown')]
dropdown = mobile[mobile.index('/* ==== user dropdown'):mobile.index('/* ==== API modal')]
before = before.replace('width:1440px; height:1000px; position:relative; overflow:hidden;', 'min-height:100vh; min-height:100dvh; position:relative; container:screen / inline-size;')
before = before.replace('height:100%;}\n.auth__rail', 'min-height:100vh; min-height:100dvh;}\n.auth__rail')
(root / 'frontend/mockup.css').write_text(
    '/* Product styles and embedded assets from docs/fropti-admin-mockups.html. */\n'
    + embedded + before + dropdown + responsive, encoding='utf-8', newline='\n'
)
