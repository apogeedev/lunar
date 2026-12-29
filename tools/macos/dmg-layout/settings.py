# Settings for regenerating the empty installer volume with dmgbuild.
from pathlib import Path

format = "UDZO"
filesystem = "HFS+"
icon_size = 96
text_size = 14
symlinks = {"Applications": "/Applications"}

assets = Path(defines["assets"])
layout = defines.get("layout", "clean")
if layout == "clean":
    background = str(assets / "background.png")
    window_rect = ((160, 160), (540, 240))
    icon_locations = {"Lunar.app": (149, 112), "Applications": (391, 112)}
elif layout == "unsigned":
    background = str(assets / "unsigned-background.png")
    window_rect = ((160, 160), (600, 520))
    icon_locations = {"Lunar.app": (160, 141), "Applications": (440, 141)}
else:
    raise ValueError(f"Unknown Finder layout: {layout}")
