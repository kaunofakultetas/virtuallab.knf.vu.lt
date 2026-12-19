// -----------------------------------------------------------
//  [*] Types — templates
//
//  A template is an Incus image alias, the size of the VMs
//  made from it, and the way a student connects to them. The
//  connection_config shape depends on connection_type —
//  the union below is honest about that, including the
//  empty-object case.
//
//  Used by:
//    - templates.controller.ts, templates.route.ts
//    - instances.controller.ts — connection details on clone
//    - lab-profiles (types + controller), labnet.ts
// -----------------------------------------------------------

export type TemplateType = "student_vm" | "lab_vm";

// console: the VM's own screen (SPICE through Incus); ssh: a browser
// terminal over SSH; web: the VM's web UI through the :8888 proxy.
export type ConnectionType = "console" | "ssh" | "web";

export type SshConnectionConfig = {
    port?: number;
    username?: string;
    password?: string;
};

export type WebConnectionConfig = {
    port?: number;
    protocol?: "http" | "https";
};

export type ConnectionConfig =
    | SshConnectionConfig
    | WebConnectionConfig
    | Record<string, never>;

export type CreateTemplateDTO = {
    type: TemplateType;
    name: string;
    description?: string;
    image: string;
    cpu?: number;
    memory_mib?: number;
    connection_type?: ConnectionType;
    connection_config?: ConnectionConfig;
};

export type UpdateTemplateDTO = {
    type?: TemplateType;
    name?: string;
    description?: string;
    image?: string;
    cpu?: number;
    memory_mib?: number;
    visible_to_students?: boolean;
    connection_type?: ConnectionType;
    connection_config?: ConnectionConfig;
};

export type Template = {
    id: number;
    type: TemplateType;
    name: string;
    description?: string;

    image: string; // Incus image alias
    cpu: number;
    memory_mib: number;
    visible_to_students: boolean;

    connection_type: ConnectionType;
    connection_config: ConnectionConfig;

    created_at: Date;
    updated_at: Date;
};
