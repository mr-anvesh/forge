//! Phase D collects raw measurements. Phase E normalizes against a reference.
pub const SUITE: &str = "forge-linux-r1";
pub const SCRIPT: &str = include_str!("benchmark.py");

pub fn validate(data: &[u8]) -> Result<serde_json::Value, &'static str> {
    let v: serde_json::Value =
        serde_json::from_slice(data).map_err(|_| "bad benchmark response")?;
    if v["suite"] != SUITE || !v["unix_time"].is_u64() {
        return Err("unknown suite or missing calibration date");
    }
    for name in [
        "compile",
        "javascript",
        "compression",
        "memory",
        "disk",
        "crypto",
    ] {
        if !v["median_ns"][name].as_u64().is_some_and(|n| n > 0) {
            return Err("missing component measurement");
        }
    }
    Ok(v)
}

#[cfg(test)]
mod tests {
    use super::*;
    #[test]
    fn reject_missing_metrics() {
        assert!(validate(br#"{"suite":"forge-linux-r1","unix_time":100}"#).is_err());
    }
}
