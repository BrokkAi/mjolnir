//! A fixed-size map for scenarios with keys 1 and 2.
#[derive(Clone, Copy, Debug, Default, Hash, PartialEq, Eq)]
pub(super) struct Journal([Option<u8>; 3]);
impl Journal {
    pub(super) fn get(&self, key: &u8) -> Option<&u8> {
        self.0[usize::from(*key)].as_ref()
    }
    pub(super) fn contains_key(&self, key: &u8) -> bool {
        self.get(key).is_some()
    }
    pub(super) fn insert(&mut self, key: u8, value: u8) {
        self.0[usize::from(key)] = Some(value);
    }
    pub(super) fn remove(&mut self, key: &u8) {
        self.0[usize::from(*key)] = None;
    }
    pub(super) fn clear(&mut self) {
        self.0 = [None; 3];
    }
    pub(super) fn is_empty(&self) -> bool {
        self.0.iter().all(Option::is_none)
    }
    pub(super) fn values(&self) -> impl Iterator<Item = &u8> {
        self.0.iter().flatten()
    }
}
