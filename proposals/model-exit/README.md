# Scheduled model exit

This note is for governance and chain reviewers who need to retire a PoC model without a sudden coefficient jump to zero. The chain applies `poc_params.model_exit_schedules` at the start of each regular PoC, before the stage recipe and coefficient freeze.

## Why a schedule exists

`coeff_min`, `coeff_max`, and the previous base coefficient must stay strictly positive, and the adaptive controller can move a base by at most `step_max` (5% on mainnet) per epoch. A pinned model such as MiniMaxAI/MiniMax-M2.7 (`coeff_min = coeff_max = 0.3024`) therefore cannot be walked to zero by ordinary `MsgUpdateParams` votes, and a zero coefficient is rejected by the calculator. The schedule is the one governance vote that both lowers the coefficient and removes the model when the next step would be zero.

## What one schedule does

Each `ModelExitSchedule` names one `model_id` and a `steps` count in `[1, 100]`. `start_epoch = 0` means the next upcoming epoch after the params write; the chain then stores that epoch on the schedule. If a vote stores a past `start_epoch` before the first snapshot, the chain also clamps that start to the upcoming epoch so a late vote still runs the full ramp. At PoC start for upcoming epoch `E`, step `N = E - start_epoch + 1`. While `N < steps`, the chain snapshots the current regular-scheme `coeff_min` and `target_share_bps` if those snapshot fields are empty, pins every scheme block of that model to `initial_coefficient * (steps - N) / steps`, and sets the regular-scheme target share to the same remaining fraction. The share never falls to or below `target_zone_bps` while the model is still listed, because validation requires a positive target to stay above that zone. Freed share is redistributed to the other models in proportion to their current regular-scheme shares so those targets still sum to 10000 bps. When `N >= steps`, the chain removes the model from `poc_params.models`, deletes the governance model, and clears the schedule. A zero coefficient is never stored. If the exiting model is `delegation_params.initial_model_id`, `replacement_initial_model_id` must name a remaining model. A later `MsgUpdateParams` that omits the schedule, or that restores the old coefficient, cancels or rewrites the wind-down.

## MiniMax proposal values

After the upgrade writes an empty schedule list, a later params vote can start the MiniMax wind-down with `model_id = MiniMaxAI/MiniMax-M2.7`, `steps = 10`, `start_epoch = 0`, and `replacement_initial_model_id = deepseek-ai/DeepSeek-V4-Flash-0731`. From the live pinned coefficient 0.3024, the ten PoC starts are 0.27216, 0.24192, 0.21168, 0.18144, 0.15120, 0.12096, 0.09072, 0.06048, 0.03024, then exit. DeepSeek is the replacement because it currently carries most inference tokens. The upgrade itself does not start this schedule.

## Rollout

The v0.2.18 handler writes an empty `model_exit_schedules` list. The live network stays unchanged until governance stores a schedule. Hosts keep serving the model during the ramp and lose the PoC assignment and the governance model on the exit epoch. After that deletion, `MsgSubmitHardwareDiff` rejects a hardware update that still names the exited model, so hosts must remove it from node configs before the exit epoch. Inference users of the exiting model have those epochs to move to a remaining model.
