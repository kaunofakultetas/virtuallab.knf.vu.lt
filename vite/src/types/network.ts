// -----------------------------------------------------------
//  [*] Types — network admin (API shapes)
//
//  Mirrors the /network/* responses the admin Network page
//  renders: group summaries and peerings.
//
//  Used by:
//    - pages/admin/Network.tsx
// -----------------------------------------------------------

export interface NetworkGroupSummary {
    id: number;
    owner_id: string;
    profile_id: number;
    profile_name: string;
    // The group owns 10.200.<slot>.0/24.
    slot: number;
    instance_count: number;
    created_at: string;
}

export interface GroupPeering {
    group_a_id: number;
    group_b_id: number;
}
