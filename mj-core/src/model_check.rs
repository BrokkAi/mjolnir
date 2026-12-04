//! Test-only helpers shared by the protocol models that Stateright checks.
//! See `.agents/plans/model-checked-relay-and-mailbox.md`.

use std::collections::HashMap;
use std::collections::hash_map::Entry;
use std::fmt::Debug;
use std::hash::{BuildHasher, Hash, RandomState};

use stateright::Model;

/// Panics with a report if any state reachable from `model`'s initial states
/// can reach itself again.
///
/// Stateright's `eventually` treats a revisited state as nonterminal, so a
/// retry loop that never settles passes it. The protocol models instead spend
/// a budget on every environment action that can recur, and never enable an
/// action that leaves the state unchanged. A cycle then means the protocol can
/// loop forever without settling, or the model left a recurring action
/// without a budget. Once this passes, every execution ends in a terminal
/// state (see [`is_terminal`]), so `always(!is_terminal || settled)` covers
/// every execution. States are identified by 64-bit fingerprints, as
/// Stateright's own checker identifies them.
#[expect(
    dead_code,
    reason = "the relay and mailbox models call it; remove this when they land"
)]
pub(crate) fn assert_acyclic<M>(model: &M)
where
    M: Model,
    M::State: Hash + Debug,
    M::Action: Clone + Debug,
{
    if let Some(report) = find_cycle(model) {
        panic!("{report}");
    }
}

/// The depth-first search behind [`assert_acyclic`]. Returns the actions
/// leading into the first cycle found, the cycle's actions, and the state
/// where the cycle starts; mutant tests use it to show a livelock is caught.
#[expect(
    dead_code,
    reason = "the relay and mailbox models call it; remove this when they land"
)]
pub(crate) fn find_cycle<M>(model: &M) -> Option<String>
where
    M: Model,
    M::State: Hash + Debug,
    M::Action: Clone + Debug,
{
    enum Mark {
        OnPath,
        Done,
    }

    struct Frame<S, A> {
        state: S,
        fingerprint: u64,
        via: Option<A>,
        unexplored: Vec<(A, S)>,
    }

    let hasher = RandomState::new();
    let fingerprint = |state: &M::State| hasher.hash_one(state);

    let mut marks: HashMap<u64, Mark> = HashMap::new();
    for init in model
        .init_states()
        .into_iter()
        .filter(|state| model.within_boundary(state))
    {
        let key = fingerprint(&init);
        let Entry::Vacant(slot) = marks.entry(key) else {
            continue;
        };
        slot.insert(Mark::OnPath);
        let unexplored = successors(model, &init);
        let mut path = vec![Frame {
            state: init,
            fingerprint: key,
            via: None,
            unexplored,
        }];
        while let Some(top) = path.last_mut() {
            let Some((action, next)) = top.unexplored.pop() else {
                let done = path.pop().expect("the path is not empty");
                marks.insert(done.fingerprint, Mark::Done);
                continue;
            };
            let key = fingerprint(&next);
            match marks.entry(key) {
                Entry::Occupied(mark) => {
                    if matches!(mark.get(), Mark::OnPath) {
                        let start = path
                            .iter()
                            .position(|frame| frame.fingerprint == key)
                            .expect("a state marked on the path is on the path");
                        let into: Vec<&M::Action> = path[1..=start]
                            .iter()
                            .filter_map(|f| f.via.as_ref())
                            .collect();
                        let mut cycle: Vec<&M::Action> = path[start + 1..]
                            .iter()
                            .filter_map(|f| f.via.as_ref())
                            .collect();
                        cycle.push(&action);
                        return Some(format!(
                            "the model can loop forever without settling\n\
                             actions into the cycle: {into:?}\n\
                             cycle: {cycle:?}\n\
                             state where the cycle starts: {:#?}",
                            path[start].state
                        ));
                    }
                }
                Entry::Vacant(slot) => {
                    slot.insert(Mark::OnPath);
                    let unexplored = successors(model, &next);
                    path.push(Frame {
                        state: next,
                        fingerprint: key,
                        via: Some(action),
                        unexplored,
                    });
                }
            }
        }
    }
    None
}

/// True when `state` has no successor in the graph [`find_cycle`] walks, so
/// the cycle check and the settled properties judge the same graph. Use it in
/// a property as `!is_terminal(model, state) || settled(state)`.
#[expect(
    dead_code,
    reason = "the relay and mailbox models call it; remove this when they land"
)]
pub(crate) fn is_terminal<M>(model: &M, state: &M::State) -> bool
where
    M: Model,
    M::Action: Clone,
{
    successors(model, state).is_empty()
}

/// The transitions the cycle search follows: each enabled action whose
/// `next_state` is `Some` and whose result is within the model's boundary,
/// the same filter Stateright's checker applies.
fn successors<M>(model: &M, state: &M::State) -> Vec<(M::Action, M::State)>
where
    M: Model,
    M::Action: Clone,
{
    let mut actions = Vec::new();
    model.actions(state, &mut actions);
    actions
        .into_iter()
        .filter_map(|action| {
            let next = model.next_state(state, action.clone())?;
            model.within_boundary(&next).then_some((action, next))
        })
        .collect()
}
