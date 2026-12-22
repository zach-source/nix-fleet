# DeepSeek-V4.1 on DGX Sparks

`modules/deepseek-v41.nix` installs DeepSeek-V4.1-Flash-1214 on a group of Sparks.

| Variant | Sparks | Weights | Recipe folder on rank 0 |
|---|---|---|---|
| `tp4` | 4 | native FP8/FP4, 510 GB download | `~/src/ds41f-4x` |
| `tp2` | 2 | EXL3 2.92 bpw, 216 GB, and 95 GB of Engram on each Spark | `~/src/dsv41` |

The module pins the recipe commit and the weight revision. It writes the recipe
settings, the fleet file, the service and the `dsv41-install` command.
These parts stay on the Sparks: weights, binaries, images and SSH keys.

## Declare a group

Use the same block on each Spark of the group. The first node is rank 0.

```nix
nixfleet.modules.deepseekV41 = {
  enable = true;
  variant = "tp2";
  nodes = [
    { name = "dgx-spark-5"; hostname = "promaxgb10-e3db"; index = 15; }
    { name = "dgx-spark-6"; hostname = "gx10-8684"; index = 16; }
  ];
};
```

`index` is the last octet on the RoCE fabric (`dgxSparkCluster.nodeIndex`).
`settings` changes a value in the recipe's `scripts/local.sh`.

## Install on new Sparks

1. Apply the config to all Sparks of the group. The model service does not start
   before the weights are there.
2. On rank 0, run `dsv41-install` as `deploy`. If a tool is missing, it prints the
   `apt-get` command. `tp4` also needs the CUDA toolkit of DGX OS.
3. If it prints an SSH key, add the key to `~/.ssh/authorized_keys` on the other
   Sparks. Then run `dsv41-install` again.
4. Run `sudo systemctl start dsv41-tp4` (or `dsv41-tp2`). The load takes 5 to 15 minutes.
5. Make sure that `curl http://127.0.0.1:8888/health` gives status 200 on rank 0.

## Change a group

- **Settings:** apply, then restart the service. An apply does not restart the model
  for a change in `settings` or `nodes`.
- **Rank order of `tp4`:** each Spark has the weight file of its own rank. Stop the
  service, apply, and run `dsv41-install` again.
- **Recipe version:** change the pinned commit in the module. Stop the service, apply,
  and run `dsv41-install` again.
