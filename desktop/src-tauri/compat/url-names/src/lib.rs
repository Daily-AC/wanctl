//! Only the two Unicode properties used in URLPattern parameter names.
//! Delegate to regex, which URLPattern already uses to match those names.
use regex::Regex;
use std::sync::LazyLock;

pub mod props {
    pub enum IdStart {}
    pub enum IdContinue {}
}

pub trait Property {
    const SET: &'static LazyLock<Regex>;
}

static START: LazyLock<Regex> = LazyLock::new(|| Regex::new(r"\p{ID_Start}").unwrap());
static CONTINUE: LazyLock<Regex> = LazyLock::new(|| Regex::new(r"\p{ID_Continue}").unwrap());

impl Property for props::IdStart {
    const SET: &'static LazyLock<Regex> = &START;
}
impl Property for props::IdContinue {
    const SET: &'static LazyLock<Regex> = &CONTINUE;
}

pub struct CodePointSetDataBorrowed<'a>(&'a LazyLock<Regex>);

impl CodePointSetDataBorrowed<'static> {
    pub const fn new<P: Property>() -> Self {
        Self(P::SET)
    }

    pub fn contains(&self, c: char) -> bool {
        self.0.is_match(c.encode_utf8(&mut [0; 4]))
    }
}

#[test]
fn url_parameters() {
    let start = CodePointSetDataBorrowed::new::<props::IdStart>();
    let more = CodePointSetDataBorrowed::new::<props::IdContinue>();
    assert!(start.contains('名'));
    assert!(!start.contains('2'));
    assert!(more.contains('2'));
    assert!(!more.contains('/'));
}
