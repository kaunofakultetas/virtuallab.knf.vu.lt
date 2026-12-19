// -----------------------------------------------------------
//  [*] Types — templates (API shapes)
//
//  Nearly every field optional, because the admin pages
//  build partial templates while editing; utils/templates.ts
//  normalises what the API returns into this shape.
//
//  Used by:
//    - utils/templates.ts, pages/admin/Templates.tsx,
//      TemplateDetails.tsx, TemplateFormDialog.tsx
// -----------------------------------------------------------

// console — the VM's own screen over SPICE; ssh — a browser terminal;
// web — the VM's web UI through the :8888 proxy.
export type ConnectionType = "console" | "ssh" | "web";

export interface Template {
    id: string | number;
    name?: string;
    type?: string;
    image?: string; // Incus image alias
    cpu?: number;
    memory_mib?: number;
    description?: string;
    visible_to_students?: boolean;
    connection_type?: ConnectionType;
    connection_config?: {
        port?: number;
        protocol?: "http" | "https";
        username?: string;
        password?: string;
    };
}
