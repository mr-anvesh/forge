//! Versioned fixed-work medians. The server owns the approved reference.
pub const SUITE: &str = "forge-linux-r2";
pub const SCRIPT: &str = include_str!("benchmark.py");

pub fn validate(data: &[u8]) -> Result<serde_json::Value, &'static str> {
    let v: serde_json::Value =
        serde_json::from_slice(data).map_err(|_| "bad benchmark response")?;
    if v["suite"] != SUITE || v["unix_time"].as_i64().unwrap_or_default() <= 0 {
        return Err("unknown suite or missing calibration date");
    }
    if v["median_ns"].as_object().map(|o| o.len()) != Some(6) {
        return Err("unexpected benchmark components");
    }
    for name in [
        "compile",
        "javascript",
        "compression",
        "memory",
        "disk",
        "crypto",
    ] {
        if !v["median_ns"][name].as_i64().is_some_and(|n| n > 0) {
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
        assert!(validate(br#"{"suite":"forge-linux-r2","unix_time":100}"#).is_err());
    }
}
