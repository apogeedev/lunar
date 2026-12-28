# Settings for regenerating the empty installer volume with dmgbuild.
from pathlib import Path

format = "UDZO"
filesystem = "HFS+"
background = str(Path(defines["assets"]) / "background.png")
window_rect = ((160, 160), (540, 240))
icon_size = 96
text_size = 14
icon_locations = {"Lunar.app": (149, 112), "Applications": (391, 112)}
symlinks = {"Applications": "/Applications"}
