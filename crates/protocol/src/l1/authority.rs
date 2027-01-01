//! Decode the trusted Ethereum network before checking any history. The Go
//! archive keeps exported field names, while network files use camelCase.
use super::{HOODI_GENESIS, HOODI_GLOAS_SLOT, MAINNET, MINIMAL, Preset, Root, fixed};
use alloy_primitives::B256;
use anyhow::{Context, Result, ensure};
use serde::de::{Deserialize, Deserializer, Error, MapAccess, Visitor};
use serde_json::{Map, Value};
use std::{fmt, num::NonZeroU64};

/// Decode an Authority file before passing its JSON to authentication or replay.
/// Deserializing directly to Value would silently overwrite repeated names.
pub fn decode_authority(raw: &[u8]) -> serde_json::Result<Value> {
    Ok(serde_json::from_slice::<Field>(raw)?.0)
}

// Authority files contain nested objects and scalar fields only. Let serde_json
// decode the tokens and preserve integer precision for the profile checks.
struct Field(Value);

impl<'de> Deserialize<'de> for Field {
    fn deserialize<D: Deserializer<'de>>(decoder: D) -> Result<Self, D::Error> {
        decoder.deserialize_any(FieldVisitor)
    }
}

struct FieldVisitor;

impl<'de> Visitor<'de> for FieldVisitor {
    type Value = Field;

    fn expecting(&self, f: &mut fmt::Formatter) -> fmt::Result {
        f.write_str("an Authority object or scalar")
    }

    fn visit_map<A: MapAccess<'de>>(self, mut fields: A) -> Result<Field, A::Error> {
        let mut object = Map::new();
        while let Some(name) = fields.next_key::<String>()? {
            if object.contains_key(&name) {
                return Err(A::Error::custom(format!(
                    "duplicate authority field {name}"
                )));
            }
            object.insert(name, fields.next_value::<Field>()?.0);
        }
        Ok(Field(Value::Object(object)))
    }

    fn visit_bool<E>(self, v: bool) -> Result<Field, E> {
        Ok(Field(v.into()))
    }
    fn visit_str<E>(self, v: &str) -> Result<Field, E> {
        Ok(Field(v.into()))
    }
    fn visit_i64<E>(self, v: i64) -> Result<Field, E> {
        Ok(Field(v.into()))
    }
    fn visit_u64<E>(self, v: u64) -> Result<Field, E> {
        Ok(Field(v.into()))
    }
    fn visit_f64<E>(self, v: f64) -> Result<Field, E> {
        Ok(Field(v.into()))
    }
    fn visit_unit<E>(self) -> Result<Field, E> {
        Ok(Field(Value::Null))
    }
}

/// An Ethereum network validated against the supported V1 profiles.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Authority {
    network: Value,
    pub(super) genesis: B256,
    chain_id: u64,
    pub(super) genesis_time: u64,
    pub(super) validators: Root,
    pub(super) duration: u64,
    pub(super) fork: [u8; 4],
    pub(super) checkpoint: Root,
    pub(super) first_slot: u64,
    pub(super) preset: &'static Preset,
    pub(super) schedule: BlobSchedule,
}

fn field<'a>(auth: &'a Value, name: &str, exported: &str) -> Result<&'a Value> {
    match (auth.get(name), auth.get(exported)) {
        (Some(value), None) | (None, Some(value)) => Ok(value),
        (Some(_), Some(_)) => anyhow::bail!("duplicate authority field {name}"),
        _ => anyhow::bail!("missing or unknown field {name}"),
    }
}

pub(super) fn genesis(auth: &Value) -> Result<B256> {
    Ok(fixed::<32>(field(auth, "genesis", "Genesis")?)?.into())
}

// A shard must bind every configured value, including fields that are not
// needed to price the current Anchor. Only the five wire aliases are equivalent.
fn normalize_fields(auth: &Value) -> Result<Value> {
    let mut network = Map::new();
    for (name, exported) in [
        ("chain", "Chain"),
        ("genesis", "Genesis"),
        ("beaconGenesis", "BeaconGenesis"),
        ("slotSeconds", "SlotSeconds"),
        ("lightClient", "LightClient"),
    ] {
        network.insert(name.into(), field(auth, name, exported)?.clone());
    }
    if let Some(preset) = auth.get("preset") {
        network.insert("preset".into(), preset.clone());
    }
    ensure!(
        auth.as_object().context("authority")?.len() == network.len(),
        "unknown field in authority"
    );
    Ok(Value::Object(network))
}

impl Authority {
    /// Complete configuration with the network file spelling for shard continuity.
    pub fn as_json(&self) -> &Value {
        &self.network
    }

    pub fn genesis_hash(&self) -> B256 {
        self.genesis
    }

    pub fn chain_id(&self) -> u64 {
        self.chain_id
    }

    pub fn authenticate(&self, evidence: &Value) -> Result<super::Anchor> {
        super::verify_anchor(self, evidence)
    }

    /// Authenticate an UPDATE and require a strictly newer execution block.
    pub fn successor(&self, parent: &super::Anchor, history: &Value) -> Result<super::Anchor> {
        super::verify_observation(self, parent, history)?.context("non-advancing anchor")
    }

    pub(super) fn execution_slot(&self, time: u64, beacon_slot: u64) -> Result<u64> {
        let elapsed = time
            .checked_sub(self.genesis_time)
            .context("execution timestamp")?;
        let slot = elapsed / self.duration;
        ensure!(
            elapsed.is_multiple_of(self.duration) && (self.first_slot..beacon_slot).contains(&slot),
            "execution timestamp"
        );
        Ok(slot)
    }

    /// Check the active fork when reopening an independently approved Anchor.
    /// Its full evidence and fee remain the responsibility of the approver.
    pub fn check_published_schedule(&self, published: &super::Anchor) -> Result<()> {
        ensure!(
            published.fork_version == self.fork,
            "published fork version"
        );
        self.execution_slot(published.time, published.slot)?;
        self.schedule.fraction_at(published.time)?;
        Ok(())
    }

    /// Validate a network file the way the node reads it.
    pub fn from_json(auth: &Value) -> Result<Self> {
        Self::parse(auth)
    }

    /// Validate a network file or an approved parent, including all configured forks.
    pub fn parse(auth: &Value) -> Result<Self> {
        let auth = normalize_fields(auth)?;
        let preset = match auth.get("preset") {
            None => &MAINNET,
            Some(v) if v == "mainnet" => &MAINNET,
            Some(v) if v == "minimal" => &MINIMAL,
            _ => anyhow::bail!("unsupported Beacon preset"),
        };
        let genesis = B256::from(fixed::<32>(&auth["genesis"])?);
        let config = &auth["chain"];
        let chain_id = config["chainId"]
            .as_u64()
            .context("missing Ethereum chain ID")?;
        let beacon = &auth["beaconGenesis"];
        let duration = auth["slotSeconds"].as_u64().context("slot duration")?;
        let client = &auth["lightClient"];
        let fork =
            fixed::<4>(&client["ForkVersion"]).context("invalid hexadecimal fork version")?;
        let checkpoint = fixed(&client["Checkpoint"])?;
        let genesis_time = super::text(&beacon["genesis_time"])?;
        ensure!(
            genesis_time.bytes().all(|c| c.is_ascii_digit()),
            "invalid genesis_time"
        );
        let genesis_time = genesis_time.parse()?;
        let validators = fixed(&beacon["genesis_validators_root"])?;
        // Every required field was read exactly once above. No other keys
        // (in particular, no caller-selected Beacon schedule) are supported.
        ensure!(
            client.as_object().context("light client")?.len() == 2
                && beacon.as_object().context("Beacon genesis")?.len() == 2,
            "unknown field in authority"
        );
        let first_slot = if genesis == HOODI_GENESIS {
            let network: Value =
                serde_json::from_str(include_str!("../../../../spec/protocol/hoodi.json"))?;
            ensure!(
                config == &network["chain"]
                    && beacon == &network["beaconGenesis"]
                    && auth["preset"] == network["preset"]
                    && duration == network["slotSeconds"]
                    && fork == fixed::<4>(&network["forkVersion"])?,
                "wrong Hoodi network profile"
            );
            HOODI_GLOAS_SLOT
        } else {
            ensure!(
                chain_id == 754157 && !genesis.is_zero() && validators != [0; 32],
                "unsupported authority profile"
            );
            check_chain(config)?;
            ensure!(
                config["londonBlock"] == 0
                    && config["osakaTime"] == 0
                    && config["amsterdamTime"] == 0,
                "Amsterdam genesis required"
            );
            ensure!(matches!(duration, 2 | 3), "slot duration");
            ensure!(fork == [7, 11, 129, 237], "unsupported fork");
            0
        };
        let schedule = BlobSchedule::parse(config)?;
        Ok(Self {
            network: auth,
            genesis,
            chain_id,
            genesis_time,
            validators,
            duration,
            fork,
            checkpoint,
            first_slot,
            preset,
            schedule,
        })
    }
}

// geth CheckConfigForkOrder, in activation order. The boolean marks required
// block forks. Time forks with no Blob entry inherit the previous parameters.
const BLOCK_FORKS: &[(&str, bool)] = &[
    ("homesteadBlock", true),
    ("daoForkBlock", false),
    ("eip150Block", true),
    ("eip155Block", true),
    ("eip158Block", true),
    ("eip170Block", false),
    ("byzantiumBlock", true),
    ("constantinopleBlock", true),
    ("petersburgBlock", true),
    ("istanbulBlock", true),
    ("muirGlacierBlock", false),
    ("berlinBlock", true),
    ("londonBlock", true),
    ("arrowGlacierBlock", false),
    ("grayGlacierBlock", false),
    ("mergeNetsplitBlock", false),
];
const TIME_FORKS: &[(&str, Option<&str>)] = &[
    ("shanghaiTime", None),
    ("cancunTime", Some("cancun")),
    ("pragueTime", Some("prague")),
    ("osakaTime", None),
    ("bpo1Time", Some("bpo1")),
    ("bpo2Time", Some("bpo2")),
    ("amsterdamTime", None),
    ("bogotaTime", None),
    ("bpo3Time", Some("bpo3")),
    ("bpo4Time", Some("bpo4")),
    ("bpo5Time", Some("bpo5")),
];

/// The blob forks of the authority: the activation key of each and its
/// schedule name, in activation order.
pub fn blob_forks() -> impl Iterator<Item = (&'static str, &'static str)> {
    TIME_FORKS
        .iter()
        .filter_map(|&(time, name)| name.map(|name| (time, name)))
}

fn check_fields(value: &Value, allowed: &[&str]) -> Result<()> {
    for key in value
        .as_object()
        .context("expected configuration object")?
        .keys()
    {
        ensure!(allowed.contains(&key.as_str()), "unknown field {key}");
    }
    Ok(())
}

fn check_chain(config: &Value) -> Result<()> {
    for (key, v) in config.as_object().context("chain configuration")? {
        match key.as_str() {
            "chainId" | "blobSchedule" => {}
            "depositContractAddress" => {
                fixed::<20>(v)?;
            }
            "daoForkSupport" => ensure!(v.is_null() || v.is_boolean(), "invalid {key}"),
            "ethash" | "clique" if v.is_null() => {}
            "ethash" => check_fields(v, &[])?,
            "clique" => {
                check_fields(v, &["epoch", "period"])?;
                for field in ["epoch", "period"] {
                    ensure!(
                        v[field].is_null() || v[field].is_u64(),
                        "invalid clique {field}"
                    );
                }
            }
            name if matches!(
                name,
                "eip170Time" | "binaryTrieTime" | "terminalTotalDifficulty"
            ) || BLOCK_FORKS.iter().any(|&(k, _)| k == name)
                || TIME_FORKS.iter().any(|&(k, _)| k == name) =>
            {
                ensure!(
                    v.is_null() || v.is_u64(),
                    "invalid unsigned execution parameter {key}"
                );
            }
            _ => anyhow::bail!("unknown field {key}"),
        }
    }
    ensure!(
        config["eip170Block"].is_null() || config["eip170Time"].is_null(),
        "eip170Block and eip170Time are mutually exclusive"
    );
    let mut previous = 0;
    for &(name, required) in BLOCK_FORKS {
        if let Some(block) = config[name].as_u64() {
            ensure!(block >= previous, "unsupported fork ordering at {name}");
            previous = block;
        } else {
            ensure!(!required, "missing fork {name}");
        }
    }
    ensure!(config["shanghaiTime"].is_u64(), "missing fork shanghaiTime");
    ensure!(
        TIME_FORKS
            .iter()
            .filter_map(|&(name, _)| config[name].as_u64())
            .is_sorted(),
        "unsupported fork ordering"
    );
    Ok(())
}

#[derive(Clone, Debug, PartialEq, Eq)]
struct BlobFork {
    time: u64,
    max: i64,
    fraction: NonZeroU64,
}

#[derive(Clone, Debug, PartialEq, Eq)]
pub(super) struct BlobSchedule(Vec<BlobFork>);

impl BlobSchedule {
    fn parse(config: &Value) -> Result<Self> {
        let schedule = &config["blobSchedule"];
        if !schedule.is_null() {
            for key in schedule.as_object().context("blobSchedule object")?.keys() {
                ensure!(
                    TIME_FORKS.iter().any(|&(_, f)| f == Some(key.as_str())),
                    "unknown field {key} in blobSchedule"
                );
            }
        }
        let mut active = Vec::new();
        for &(time, name) in TIME_FORKS {
            let Some(name) = name else { continue };
            let start = config[time].as_u64();
            let blob = &schedule[name];
            if blob.is_null() {
                ensure!(
                    start.is_none(),
                    "missing entry for fork {name:?} in blobSchedule"
                );
                continue;
            }
            check_fields(blob, &["target", "max", "baseFeeUpdateFraction"])?;
            let count = |key: &str| -> Result<i64> {
                if blob[key].is_null() {
                    return Ok(0);
                }
                let n = blob[key]
                    .as_i64()
                    .with_context(|| format!("invalid {name} {key}"))?;
                ensure!(n >= 0, "{name}: {key} < 0");
                Ok(n)
            };
            count("target")?;
            let max = count("max")?;
            let fraction = blob["baseFeeUpdateFraction"]
                .as_u64()
                .and_then(NonZeroU64::new)
                .with_context(|| {
                    format!("{name}: invalid update fraction (baseFeeUpdateFraction)")
                })?;
            if let Some(start) = start {
                active.push(BlobFork {
                    time: start,
                    max,
                    fraction,
                });
            }
        }
        Ok(Self(active))
    }

    pub fn fraction_at(&self, time: u64) -> Result<NonZeroU64> {
        self.0
            .iter()
            .rev()
            .find(|fork| fork.time <= time)
            .filter(|fork| fork.max > 0)
            .map(|fork| fork.fraction)
            .context("missing historical blob schedule")
    }
}
