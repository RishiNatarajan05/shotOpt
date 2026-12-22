# Source attribution

Test content used by this repository is not original work. It is redistributed
under the license below, and no source file is committed to git.

## Tears of Steel

- Author: Blender Foundation (https://mango.blender.org/)
- License: Creative Commons Attribution 3.0 Unported (CC BY 3.0)
- License text: https://creativecommons.org/licenses/by/3.0/
- Obtained from: Xiph.org media archive, <https://media.xiph.org/tearsofsteel/>
- Mode used: `png`
- Exact files: `https://media.xiph.org/tearsofsteel/tearsofsteel-1080-png/graded_edit_final_%05d.png`, frames 4801 to 7680

### Clip derived for this project

| field | value |
|---|---|
| path | `work/sources/tos_png_f4800+2880.mkv` |
| source frame range | `[4800, 7680)` (0-indexed) |
| frames | 2880 |
| frame rate | 24/1 |
| container / codec | Matroska / FFV1 level 3 (mathematically lossless) |
| pixel format | yuv420p |
| size on disk | 2466063774 bytes |
| sha256 | `5b2335e9c0c67da52de61ad88cccb41aaa714c1f5d948595a126cd3596149bbd` |

Reproduce with:

```
./scripts/fetch_source.sh --mode png --start-frame 4800 --frames 2880
```

Attribution required by CC BY 3.0: "Tears of Steel" by Blender Foundation, licensed under
CC BY 3.0. Changes made: a 2880 frame excerpt was extracted and stored
losslessly; no audio is retained.
