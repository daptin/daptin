"""Summarize native TURN measurements. Raw reports stay in the private run directory."""
import json
import math
import pathlib
import sys


def summarize(path):
    report = json.loads(path.read_text())
    if not report.get("passed") or not report["relay_only"] or len(report["results"]) != report["cycles"]:
        raise ValueError("incomplete native TURN measurement")
    for cycle, result in enumerate(report["results"], 1):
        if "evidence" in result:
            part = path.with_name(f"{path.name}.{cycle:02d}.json")
            result = json.loads(part.read_text())
        viewers = result["viewers"]
        tracks = viewers * report["publishers"] // report["rooms"]
        sessions = viewers + report["publishers"]
        if (not result["passed"] or result["measured_seconds"] < report["sample_duration_seconds"]
                or result["subscriptions"] != 2 * tracks or result["sessions"] != sessions
                or result["selected_relay_ports"] != sessions):
            raise ValueError("incomplete session, subscription or relay evidence")
        samples = result["samples"]
        previous = dict(audio_packets=[0] * tracks, video_packets=[0] * tracks)
        for sample in samples:
            for key, counts in previous.items():
                if len(sample[key]) != tracks or any(a >= b for a, b in zip(counts, sample[key])):
                    raise ValueError(f"missing or stalled {key}")
                previous[key] = sample[key]
        first, last = samples[0], samples[-1]
        duration = last["seconds"] - first["seconds"]
        latency = sorted(result["admission_to_media_ms"])
        if duration <= 0 or len(latency) != viewers:
            raise ValueError("missing measurement interval or admission evidence")
        yield dict(cycle=cycle, publishers=report["publishers"], rooms=report["rooms"],
                   viewers=viewers, subscriptions=tracks * 2, samples=len(samples),
                   seconds=result["measured_seconds"], admission_p95_ms=latency[math.ceil(.95 * viewers) - 1],
                   selected_relay_ports=sessions, pool_size=report["relay_max_port"] - report["relay_min_port"] + 1,
                   server_cores=(last["runtime"]["cpu_seconds"] - first["runtime"]["cpu_seconds"]) / duration,
                   server_peak_rss=max(s["runtime"]["rss_bytes"] for s in samples),
                   idle_rss_before=result["before"]["rss_bytes"], idle_rss_after=result["after_close"]["rss_bytes"],
                   goroutines_before=result["before"]["goroutines"], goroutines_after=result["after_close"]["goroutines"],
                   generator_cores=(last["generator_cpu_seconds"] - first["generator_cpu_seconds"]) / duration,
                   generator_cpus=report["generator_cpus"], generator_peak_rss=max(s["generator_rss_bytes"] for s in samples),
                   generator_rx_mbps=8e-6 * (last["generator_rx_bytes"] - first["generator_rx_bytes"]) / duration,
                   generator_tx_mbps=8e-6 * (last["generator_tx_bytes"] - first["generator_tx_bytes"]) / duration)


if __name__ == "__main__":
    print(json.dumps(list(summarize(pathlib.Path(sys.argv[1]))), indent=2))
