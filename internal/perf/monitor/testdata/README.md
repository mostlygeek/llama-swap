# Monitor fixtures

Real output captured from each monitor's source, one directory per monitor.
Each test feeds one monitor's files to that monitor only, so no test depends
on the machine it runs on or on another monitor.

```
<monitor>/<machine>[.ext]   one file, or a directory when the monitor reads several
```

## Machines

| Name | Hardware | OS | Captured |
| --- | --- | --- | --- |
| `strix-halo-r9700` | AMD Ryzen AI Max+ 395 (Strix Halo, Radeon 8060S iGPU, 128 GB) with an AMD Radeon AI PRO R9700 in a USB4 enclosure; both GPUs idle and awake | Ubuntu, kernel 7.0.0-38-generic | 2026-11-29 |
| `p40-3090` | Dual Intel Xeon E5-2699 v4 (44 cores, 128 GB) with two NVIDIA Tesla P40s and two GeForce RTX 3090s, driver 580.178.04; all GPUs idle | Ubuntu 24.04, kernel 6.8.0-147-generic | 2026-11-28 |
| `m1-pro` | Apple M1 Pro (10-core CPU, 16-core GPU, 32 GB); GPU lightly loaded by the desktop | macOS 15.8.3 | 2026-11-28 |
| `v100-32gb` | Dual NVIDIA Tesla V100-PCIE-32GB (Volta, sm_70), driver 580.196.07; GPUs idle | NixOS 26.11 (Zokor), kernel 6.18.67 | 2026-12-22 |
| `rtx3070ti-680m` | Lenovo laptop: AMD Ryzen 7 6800H (Radeon 680M iGPU, 16 GB) with an NVIDIA GeForce RTX 3070 Ti Laptop GPU, driver 566.03 (AMD 32.0.21045.16010), and a virtual display driver (MTT); both GPUs idle | Windows 11 Home, build 26300 | 2026-11-28 |

## Monitors

| Path | Captured with |
| --- | --- |
| `sysmon/<machine>/` | `/proc/stat`, `meminfo`, `vmstat`, `loadavg` and `net/dev`; `stat.prev` is `/proc/stat` 5s earlier. The test points gopsutil's `HOST_PROC` at a copy. |
| `sysfs/strix-halo-r9700/` | `sysfs.json`: the files sysfs reads under `/sys` for each card, plus the `device` and `driver` symlinks. `amdgpu.ids` and `pci.ids`: the lines for these GPUs from libdrm 2.4.131 and hwdata 2026.02.12. |
| `rocm-smi/strix-halo-r9700.csv` | `rocm-smi -i -P -t -f -u --showmemuse --showmeminfo vram --showproductname --showbus --csv` (ROCm SMI lib 7.8.0) |
| `lactd/<machine>.json` | `list_devices` and `device_stats` replies from `/run/lactd.sock` (LACT 0.9.0), the `data` field only |
| `nvidia-smi/v100-32gb/` | `dmon.txt`: `nvidia-smi dmon -s t -c 3` (NVIDIA-SMI 580.196.07). `links.csv`: `nvidia-smi --query-gpu=index,name,uuid,pci.bus_id,pcie.link.gen.current,pcie.link.width.current --format=csv,noheader,nounits`. |
| `nvidia-smi/p40-3090/` | `bus-ids.csv`: `nvidia-smi --query-gpu=uuid,pci.bus_id --format=csv,noheader,nounits`, which the monitor runs once at start. `loop.csv`: two intervals of `nvidia-smi --query-gpu=index,name,uuid,temperature.gpu,utilization.gpu,memory.used,memory.total,fan.speed,power.draw --format=csv,noheader,nounits --loop 1`. |
| `ioreg/m1-pro.txt` | `ioreg -r -c IOGPU -d 1 -f` |
| `mactop/m1-pro.jsonl` | two lines of `mactop --headless --format json --interval 1000` (mactop 2.1.3) |
| `d3dkmt/rtx3070ti-680m.json` | `D3DKMT_CAPTURE=$PWD/testdata/d3dkmt/rtx3070ti-680m.json go test -run TestD3dkmt_Capture .` in `internal/perf/monitor`: what the monitor reads through D3DKMT for every adapter, including the ones it skips |

## Notes

- On `strix-halo-r9700` the tools were run a few seconds apart, so values
  such as power differ between files. rocm-smi reads 13 W idle on the R9700
  where sysfs and lactd read 1 W and 11 W: its own reads wake the card.
- On `p40-3090` the P40s are passively cooled and report no fan speed.
  sysfs finds nothing there, since the proprietary driver creates no hwmon
  sensors. lactd reads the 3090s' VRAM temperature through NvAPI, which
  nvidia-smi reports as N/A on GeForce cards. After a suspend the LACT
  daemon reported no GPUs until it was restarted.
- `sysfs.json` is a file list rather than a directory tree because sysfs
  paths contain colons, which Windows checkouts cannot create.
- Identifying data was removed: GPU UUIDs and rocm-smi's GUIDs were
  replaced, `btime` in `stat` is fixed, and only the `lo`, ethernet and wifi
  interfaces are kept in `net/dev`. Serial numbers (`unique_id`,
  `serial_number`) were never captured.
- On `rtx3070ti-680m` the first adapter is the MTT virtual display, an
  indirect display adapter rendering on the iGPU: it reports the iGPU's
  segments, temperature and power as its own, so the monitor skips it. D3DKMT
  reads the AMD iGPU's power (4.1 W) but not the NVIDIA GPU's. The LUIDs
  change every boot and identify nothing.
- From mactop only hardware and sensor fields are kept. `timestamp`,
  `processes`, `volumes`, `network_links`, `net_disk`, `thunderbolt_info`
  (it holds switch UIDs), `tb_net_*` and `rdma_status` were dropped. In
  ioreg, `fLastSubmissionPID` is set to 0.
- mactop streams one JSON object per line. With `--count` it prints a JSON
  array across lines instead, which the monitor does not parse; it never
  passes `--count`.
