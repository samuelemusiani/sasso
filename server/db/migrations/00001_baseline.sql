-- +goose Up
CREATE TABLE globals (
    id bigserial PRIMARY KEY,
    created_at timestamp with time zone,
    updated_at timestamp with time zone,
    deleted_at timestamp with time zone,
    version text
);
CREATE INDEX idx_globals_deleted_at ON globals (deleted_at);

CREATE TABLE realms (
    id bigserial PRIMARY KEY,
    created_at timestamp with time zone,
    updated_at timestamp with time zone,
    deleted_at timestamp with time zone,
    name text NOT NULL,
    description text NOT NULL,
    type text DEFAULT 'local' NOT NULL
);
CREATE INDEX idx_realms_deleted_at ON realms (deleted_at);
CREATE UNIQUE INDEX idx_realms_name ON realms (name);

CREATE TABLE ldap_realms (
    realm_id bigserial PRIMARY KEY,
    realm_created_at timestamp with time zone,
    realm_updated_at timestamp with time zone,
    realm_deleted_at timestamp with time zone,
    realm_name text NOT NULL,
    realm_description text NOT NULL,
    realm_type text DEFAULT 'local' NOT NULL,
    url text NOT NULL,
    user_base_dn text NOT NULL,
    bind_dn text NOT NULL,
    password text NOT NULL,
    login_filter text NOT NULL,
    maintainer_group_dn text NOT NULL,
    admin_group_dn text NOT NULL,
    mail_attribute text DEFAULT 'mail' NOT NULL,
    username_attribute text DEFAULT 'uid' NOT NULL
);
CREATE INDEX idx_ldap_realms_deleted_at ON ldap_realms (realm_deleted_at);
CREATE UNIQUE INDEX idx_ldap_realms_name ON ldap_realms (realm_name);

CREATE TABLE users (
    id bigserial PRIMARY KEY,
    created_at timestamp with time zone,
    updated_at timestamp with time zone,
    deleted_at timestamp with time zone,
    username text NOT NULL,
    password bytea,
    email text NOT NULL,
    realm_id bigint NOT NULL,
    role varchar(20) DEFAULT 'user' NOT NULL,
    max_cores bigint NOT NULL,
    max_ram bigint NOT NULL,
    max_disk bigint NOT NULL,
    max_nets bigint NOT NULL,
    CONSTRAINT chk_users_role CHECK (role IN ('admin', 'user', 'maintainer')),
    CONSTRAINT fk_realms_users FOREIGN KEY (realm_id) REFERENCES realms (id)
);
CREATE UNIQUE INDEX idx_email_realm ON users (email, realm_id);
CREATE UNIQUE INDEX idx_username_realm ON users (username, realm_id);
CREATE INDEX idx_users_deleted_at ON users (deleted_at);

CREATE TABLE settings (
    id bigserial PRIMARY KEY,
    user_id bigint NOT NULL,
    mail_port_forward_notification boolean DEFAULT true NOT NULL,
    mail_vm_status_update_notification boolean DEFAULT true NOT NULL,
    mail_global_ssh_keys_change_notification boolean DEFAULT true NOT NULL,
    mail_vm_expiration_notification boolean DEFAULT true NOT NULL,
    mail_vm_eliminated_notification boolean DEFAULT true NOT NULL,
    mail_vm_stopped_notification boolean DEFAULT true NOT NULL,
    mail_ssh_keys_changed_on_vm_notification boolean DEFAULT true NOT NULL,
    mail_user_invitation_notification boolean DEFAULT true NOT NULL,
    mail_user_removal_from_group_notification boolean DEFAULT true NOT NULL,
    mail_lifetime_of_vm_expired_notification boolean DEFAULT true NOT NULL,
    telegram_port_forward_notification boolean DEFAULT true NOT NULL,
    telegram_vm_status_update_notification boolean DEFAULT true NOT NULL,
    telegram_global_ssh_keys_change_notification boolean DEFAULT true NOT NULL,
    telegram_vm_expiration_notification boolean DEFAULT true NOT NULL,
    telegram_vm_eliminated_notification boolean DEFAULT true NOT NULL,
    telegram_vm_stopped_notification boolean DEFAULT true NOT NULL,
    telegram_ssh_keys_changed_on_vm_notification boolean DEFAULT true NOT NULL,
    telegram_user_invitation_notification boolean DEFAULT true NOT NULL,
    telegram_user_removal_from_group_notification boolean DEFAULT true NOT NULL,
    telegram_lifetime_of_vm_expired_notification boolean DEFAULT true NOT NULL,
    CONSTRAINT fk_users_settings FOREIGN KEY (user_id) REFERENCES users (id)
);
CREATE UNIQUE INDEX idx_user_key ON settings (user_id);

CREATE TABLE ssh_keys (
    id bigserial PRIMARY KEY,
    created_at timestamp with time zone,
    updated_at timestamp with time zone,
    name varchar(255) NOT NULL,
    key text NOT NULL,
    user_id bigint NOT NULL,
    global boolean DEFAULT false,
    CONSTRAINT fk_users_ssh_keys FOREIGN KEY (user_id) REFERENCES users (id)
);

CREATE TABLE telegram_bots (
    id bigserial PRIMARY KEY,
    created_at timestamp with time zone,
    updated_at timestamp with time zone,
    name varchar(255) NOT NULL,
    notes text,
    token varchar(255) NOT NULL,
    chat_id varchar(255) NOT NULL,
    user_id bigint NOT NULL,
    enabled boolean DEFAULT true NOT NULL,
    CONSTRAINT fk_users_telegram_bots FOREIGN KEY (user_id) REFERENCES users (id)
);

CREATE TABLE notifications (
    id bigserial PRIMARY KEY,
    created_at timestamp with time zone,
    updated_at timestamp with time zone,
    status text DEFAULT 'pending'',''sent' NOT NULL,
    body text NOT NULL,
    subject varchar(255) NOT NULL,
    email boolean NOT NULL,
    telegram boolean NOT NULL,
    user_id bigint NOT NULL
);

CREATE TABLE wireguard_peers (
    id bigserial PRIMARY KEY,
    created_at timestamp with time zone,
    updated_at timestamp with time zone,
    ip text NOT NULL,
    peer_private_key text NOT NULL,
    user_id bigint NOT NULL,
    CONSTRAINT fk_users_wireguard_peers FOREIGN KEY (user_id) REFERENCES users (id)
);
CREATE UNIQUE INDEX idx_wireguard_peers_ip ON wireguard_peers (ip);
CREATE INDEX idx_wireguard_peers_user_id ON wireguard_peers (user_id);

CREATE TABLE groups (
    id bigserial PRIMARY KEY,
    created_at timestamp with time zone,
    updated_at timestamp with time zone,
    name text NOT NULL,
    description text,
    role text
);
CREATE UNIQUE INDEX idx_groups_name ON groups (name);

CREATE TABLE user_groups (
    user_id bigint NOT NULL,
    group_id bigint NOT NULL,
    created_at timestamp with time zone,
    role text,
    PRIMARY KEY (user_id, group_id),
    CONSTRAINT fk_user_groups_user FOREIGN KEY (user_id) REFERENCES users (id),
    CONSTRAINT fk_user_groups_group FOREIGN KEY (group_id) REFERENCES groups (id)
);

CREATE TABLE group_invitations (
    id bigserial PRIMARY KEY,
    group_id bigint,
    user_id bigint,
    role text,
    invited_by_id bigint DEFAULT 0 NOT NULL
);

CREATE TABLE group_resources (
    cores bigint NOT NULL,
    ram bigint NOT NULL,
    disk bigint NOT NULL,
    nets bigint NOT NULL,
    group_id bigint NOT NULL,
    user_id bigint NOT NULL,
    PRIMARY KEY (group_id, user_id),
    CONSTRAINT fk_groups_resources FOREIGN KEY (group_id) REFERENCES groups (id),
    CONSTRAINT fk_users_group_resource FOREIGN KEY (user_id) REFERENCES users (id)
);

CREATE TABLE vms (
    id bigserial PRIMARY KEY,
    created_at timestamp with time zone,
    updated_at timestamp with time zone,
    status varchar(20) DEFAULT 'unknown' NOT NULL,
    name varchar(20) NOT NULL,
    notes text DEFAULT '' NOT NULL,
    cores bigint DEFAULT 1 NOT NULL,
    ram bigint DEFAULT 1024 NOT NULL,
    disk bigint NOT NULL,
    template text NOT NULL,
    life_time timestamp with time zone NOT NULL,
    include_global_ssh_keys boolean NOT NULL,
    owner_id bigint NOT NULL,
    owner_type text NOT NULL,
    CONSTRAINT chk_vms_status CHECK (status IN ('running', 'stopped', 'paused', 'unknown', 'deleting', 'creating', 'pre-deleting', 'pre-creating', 'configuring', 'pre-configuring'))
);
CREATE INDEX idx_vms_owner_id ON vms (owner_id);
CREATE INDEX idx_vms_owner_type ON vms (owner_type);

CREATE TABLE vm_expiration_notifications (
    id bigserial PRIMARY KEY,
    vm_id bigint NOT NULL,
    days_before bigint NOT NULL,
    life_time timestamp with time zone,
    CONSTRAINT fk_vms_expiration_notifications FOREIGN KEY (vm_id) REFERENCES vms (id) ON DELETE CASCADE
);
CREATE INDEX idx_vm_expiration_notifications_vm_id ON vm_expiration_notifications (vm_id);

CREATE TABLE backup_requests (
    id bigserial PRIMARY KEY,
    created_at timestamp with time zone,
    updated_at timestamp with time zone,
    type varchar(20) NOT NULL,
    status varchar(20) DEFAULT 'pending' NOT NULL,
    volid text,
    vm_id bigint NOT NULL,
    attempts bigint DEFAULT 0 NOT NULL,
    owner_id bigint NOT NULL,
    owner_type text NOT NULL,
    name text NOT NULL,
    notes text NOT NULL,
    CONSTRAINT chk_backup_requests_status CHECK (status IN ('pending', 'completed', 'failed')),
    CONSTRAINT chk_backup_requests_type CHECK (type IN ('create', 'restore', 'delete'))
);
CREATE INDEX idx_backup_requests_owner_id ON backup_requests (owner_id);
CREATE INDEX idx_backup_requests_owner_type ON backup_requests (owner_type);

CREATE TABLE nets (
    id bigserial PRIMARY KEY,
    created_at bigint,
    updated_at bigint,
    name text NOT NULL,
    alias text NOT NULL,
    zone text NOT NULL,
    tag bigint NOT NULL,
    vlan_aware boolean DEFAULT false NOT NULL,
    subnet text NOT NULL,
    gateway text NOT NULL,
    status varchar(20) DEFAULT 'unknown' NOT NULL,
    owner_id bigint NOT NULL,
    owner_type text NOT NULL,
    CONSTRAINT chk_nets_status CHECK (status IN ('unknown', 'pending', 'ready', 'reconfiguring', 'creating', 'deleting', 'pre-creating', 'pre-deleting'))
);
CREATE UNIQUE INDEX idx_nets_name ON nets (name);
CREATE INDEX idx_nets_owner_id ON nets (owner_id);
CREATE INDEX idx_nets_owner_type ON nets (owner_type);
CREATE UNIQUE INDEX idx_nets_subnet ON nets (subnet) WHERE subnet <> '';
CREATE UNIQUE INDEX idx_nets_tag ON nets (tag);

CREATE TABLE port_forwards (
    id bigserial PRIMARY KEY,
    created_at timestamp with time zone,
    updated_at timestamp with time zone,
    out_port integer NOT NULL,
    dest_port integer NOT NULL,
    dest_ip text NOT NULL,
    approved boolean DEFAULT false NOT NULL,
    owner_id bigint NOT NULL,
    owner_type text NOT NULL,
    v_net_id bigint NOT NULL,
    CONSTRAINT fk_nets_port_forwards FOREIGN KEY (v_net_id) REFERENCES nets (id) ON DELETE CASCADE
);
CREATE UNIQUE INDEX idx_port_forwards_out_port ON port_forwards (out_port);
CREATE INDEX idx_port_forwards_owner_id ON port_forwards (owner_id);
CREATE INDEX idx_port_forwards_owner_type ON port_forwards (owner_type);

CREATE TABLE interfaces (
    id bigserial PRIMARY KEY,
    created_at timestamp with time zone,
    updated_at timestamp with time zone,
    local_id bigint NOT NULL,
    vm_id bigint NOT NULL,
    v_net_id bigint NOT NULL,
    vlan_tag integer DEFAULT 0 NOT NULL,
    ip_add text NOT NULL,
    gateway text NOT NULL,
    status varchar(20) DEFAULT 'creating' NOT NULL,
    CONSTRAINT chk_interfaces_status CHECK (status IN ('unknown', 'pre-creating', 'creating', 'pre-deleting', 'deleting', 'ready', 'pre-configuring', 'configuring')),
    CONSTRAINT fk_vms_interfaces FOREIGN KEY (vm_id) REFERENCES vms (id) ON DELETE CASCADE,
    CONSTRAINT fk_nets_interfaces FOREIGN KEY (v_net_id) REFERENCES nets (id) ON DELETE CASCADE
);
