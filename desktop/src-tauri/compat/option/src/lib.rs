//! The sole Option extension used by dirs-sys on XDG platforms.
#![no_std]

pub trait OptionExt<T> {
    fn contains(&self, value: &T) -> bool;
}

impl<T: PartialEq> OptionExt<T> for Option<T> {
    fn contains(&self, value: &T) -> bool {
        self.as_ref() == Some(value)
    }
}

#[test]
fn only_some_matches() {
    assert!(Some("XDG").contains(&"XDG"));
    assert!(!None::<&str>.contains(&"XDG"));
}
