// Fixtures for an isolated AWS HTTP endpoint,
// Podman, ssh and scp that let the whole of `mj ec2` run against a directory
// instead of AWS, in a child process that carries their environment.

package cli

// ec2AWSFixture handles normalized AWS requests and checks resource behavior.
const ec2AWSFixture = `if (root/'errors.json').exists():
    for error in json.loads((root/'errors.json').read_text()):
        if error['operation'] != op and not (error['operation'] == 'wait instance-running' and op == 'describe-instances' and 'InstanceIds' in request): continue
        if error.get('region', region) != region: continue
        if error.get('instance_type', request.get('InstanceType')) != request.get('InstanceType'): continue
        if error.get('zone', request.get('Placement',{}).get('AvailabilityZone')) != request.get('Placement',{}).get('AvailabilityZone'): continue
        sys.exit('An error occurred ('+error['code']+') when calling the '+op+' operation: '+error['message'])
response = {}
state = resources/'instance.json'
if op == 'get-caller-identity':
    account = (root/'account').read_text() if (root/'account').exists() else '123456789012'
    response = {'Account':account, 'Arn':f'arn:aws:iam::{account}:user/fixture'}
elif service == 'iam':
    role, profile = root/'iam-role.json', root/'iam-profile.json'
    if op in ('get-role', 'get-instance-profile'):
        path, kind = (role, 'Role') if op == 'get-role' else (profile, 'InstanceProfile')
        if not path.exists():
            sys.exit('An error occurred (NoSuchEntity) when calling the '+op+' operation: missing IAM resource')
        response = {kind:json.loads(path.read_text())}
    elif op == 'create-role':
        trust = json.loads(request['AssumeRolePolicyDocument'])
        assert trust['Statement'] == [{'Effect':'Allow', 'Principal':{'Service':'ec2.amazonaws.com'}, 'Action':'sts:AssumeRole'}]
        assert not role.exists()
        role.write_text(json.dumps({'RoleName':request['RoleName'], 'Description':request['Description']}))
        # Like AWS, CreateRole does not echo the description.
        response = {'Role':{'RoleName':request['RoleName']}}
    elif op == 'put-role-policy':
        assert request['RoleName'] == json.loads(role.read_text())['RoleName']
    elif op == 'create-instance-profile':
        assert not profile.exists()
        profile.write_text(json.dumps({'InstanceProfileName':request['InstanceProfileName'], 'Roles':[]}))
        response = {'InstanceProfile':json.loads(profile.read_text())}
    elif op == 'add-role-to-instance-profile':
        document = json.loads(profile.read_text())
        assert request['InstanceProfileName'] == document['InstanceProfileName']
        assert document['Roles'] == []
        document['Roles'].append(json.loads(role.read_text()))
        profile.write_text(json.dumps(document))
    else:
        sys.exit('unexpected IAM operation: '+op)
elif op == 'describe-instances':
    instance = json.loads(state.read_text()) if state.exists() else None
    by_id = 'InstanceIds' in request or any(f['Name']=='instance-id' for f in request.get('Filters', []))
    by_token = any(f['Name']=='client-token' for f in request.get('Filters', []))
    instances = [instance] if instance and not (root/'hide-instances').exists() and (by_token or by_id or not (root/'hide-tagged').exists()) else []
    if instances and ((by_token and (root/'hide-tagged').exists()) or (root/'untag-instance').exists()):
        import copy
        instances = [copy.deepcopy(instance)]; instances[0]['Tags'] = []
    if (root/'historical').exists() and instance:
        import copy
        old=copy.deepcopy(instance);old['InstanceId']='i-old';old['State']['Name']='terminated'
        next(t for t in old['Tags'] if t['Key']=='mj:operation')['Value']='f'*32
        instances.append(old)
    response = {'Reservations':[{'Instances':instances}] if instances else [], 'Padding':'x'*70000}
elif op == 'describe-availability-zones':
    response = {'AvailabilityZones':[{'ZoneName':region+'b'}, {'ZoneName':region+'a'}]}
elif op == 'describe-instance-type-offerings':
    filters = {f['Name']:f['Values'][0] for f in request['Filters']}
    absent = json.loads((root/'unoffered.json').read_text()) if (root/'unoffered.json').exists() else []
    response = {'InstanceTypeOfferings':[] if [region, filters['instance-type'], filters['location']] in absent else [{'InstanceType':filters['instance-type'], 'Location':filters['location']}]}
elif op == 'describe-instance-types':
    kind = {'ProcessorInfo':{'SupportedArchitectures':['x86_64']}}
    if (root/'nitro').exists(): kind['NitroEnclavesSupport'] = 'supported'
    if (root/'nvme').exists(): kind['InstanceStorageInfo'] = {'TotalSizeInGB':3800,'NvmeSupport':'required'}
    response = {'InstanceTypes':[kind]}
elif op == 'describe-subnets':
    zone = next((f['Values'][0] for f in request.get('Filters',[]) if f['Name']=='availability-zone'), region+'a')
    missing = json.loads((root/'missing-subnets.json').read_text()) if (root/'missing-subnets.json').exists() else []
    response = {'Subnets':[] if zone in missing else [{'SubnetId':'subnet-test','VpcId':'vpc-test','AvailabilityZone':zone}]}
elif op == 'get-parameter':
    if (root/'nitro').exists(): assert request['Name'] == '/aws/service/ami-amazon-linux-latest/al2023-ami-kernel-6.18-x86_64'
    else: assert request['Name'] == '/aws/service/canonical/ubuntu/server/24.04/stable/current/amd64/hvm/ebs-gp3/ami-id'
    response = {'Parameter':{'Value':'ami-test'}}
elif op == 'describe-images':
    assert request['Owners'] == ['099720109477']
    response = {'Images':[{'RootDeviceName':'/dev/sda1'}]}
elif op == 'import-key-pair':
    import base64
    assert not (resources/'key.json').exists() and not (resources/'group.json').exists(), 'previous attempt was not cleaned before retry'
    assert base64.b64decode(request['PublicKeyMaterial']).startswith(b'ssh-ed25519 ')
    (resources/'key.json').write_text(json.dumps({'KeyPairId':'key-test','Tags':request['TagSpecifications'][0]['Tags']}))
elif op == 'create-security-group':
    (resources/'group.json').write_text(json.dumps({'GroupId':'sg-test','Tags':request['TagSpecifications'][0]['Tags']}))
    response = {'GroupId':'sg-test'}
elif op == 'run-instances':
    if 'IamInstanceProfile' in request:
        profile = json.loads((root/'iam-profile.json').read_text())
        assert request['IamInstanceProfile'] == {'Name':profile['InstanceProfileName']}
        assert profile['Roles'][0]['RoleName'] == profile['InstanceProfileName']
        propagated = root/'iam-profile-propagated'
        if not propagated.exists():
            propagated.touch()
            sys.exit('An error occurred (InvalidParameterValue) when calling the RunInstances operation: Invalid IAM Instance Profile name')
    assert request['MinCount'] == request['MaxCount'] == 1
    assert request['MetadataOptions']['HttpTokens'] == 'required'
    mappings = request['BlockDeviceMappings']
    if (root/'nitro').exists():
        assert len(mappings) == 1
        assert mappings[0]['DeviceName'] == '/dev/xvda'
        ebs = mappings[0]['Ebs']
    else:
        assert len(mappings) == 2
        assert mappings[0] == {
            'DeviceName': '/dev/sda1',
            'Ebs': {'VolumeSize': 16, 'VolumeType': 'gp3', 'Encrypted': True, 'DeleteOnTermination': True},
        }
        assert mappings[1]['DeviceName'] == '/dev/sdf'
        ebs = mappings[1]['Ebs']
    assert ebs['DeleteOnTermination'] is True
    assert ebs['Encrypted'] is True
    if (root/'ebs-settings').exists():
        expected = json.loads((root/'ebs-settings').read_text())
        assert {key:ebs[key] for key in expected} == expected
    else:
        assert ebs['VolumeSize'] == 200
        assert 'Throughput' not in ebs and 'Iops' not in ebs
    import base64
    bootstrap = base64.b64decode(request['UserData']).decode()
    assert '/etc/ssh/sshd_config.d/60-mj-mux.conf' in bootstrap
    assert 'MaxSessions 200\nMaxStartups 100:30:300' in bootstrap
    assert 'sshd -t\nsystemctl reload "$ssh_unit"' in bootstrap
    assert bootstrap.index('systemctl start "$ssh_unit"') < bootstrap.index('cat > /etc/ssh/sshd_config.d/60-mj-mux.conf')
    assert 'Include /etc/ssh/sshd_config.d/*.conf' in bootstrap
    if (root/'nitro').exists():
        assert request['EnclaveOptions'] == {'Enabled':True}
        assert 'dnf install -y nftables e2fsprogs dracut git tar\n' in bootstrap
        assert '\nreboot' not in bootstrap
        assert 'nitro_enclaves.mempool=95%-1G' in bootstrap
        assert 'firecracker-v1.18.0-x86_64.tgz' in bootstrap
        assert 'release-v1.18.0-x86_64/firecracker-v1.18.0-x86_64' in bootstrap
        assert '1ac8eec866dd5eea14efecf6323e22b23eea24054545338a5b34bc5bca6623cd' in bootstrap
        assert 'go-containerregistry_Linux_x86_64.tar.gz' in bootstrap
        assert '0ab7a1d6932a213aed964ce97666c3077fe691c8606413674a8b3e0b9ec4cda0' in bootstrap
        assert 'podman' not in bootstrap.lower() and 'zfs' not in bootstrap.lower()
        assert '/mnt/ebs' not in bootstrap
    elif (root/'nvme').exists():
        assert 'cache_dir = "/mnt/nvme/mbx"' in bootstrap
        assert 'graphroot = "/mnt/nvme/podman"' in bootstrap
        assert 'mount_program = "/usr/bin/fuse-overlayfs"' in bootstrap
        assert 'Requires=mj-ec2-cache.service' in bootstrap
        assert 'ln -sfn /mnt/nvme/podman /home/ubuntu/.local/share/containers' in bootstrap
    else:
        assert 'cache_dir = "/mnt/ebs/mbx"' in bootstrap
        assert 'graphroot = "/home/ubuntu/.local/share/containers/storage"' in bootstrap
        assert 'mount_program = "/usr/bin/fuse-overlayfs"' in bootstrap
        assert '/mnt/nvme/podman' not in bootstrap
    if not (root/'nitro').exists():
        assert ' zfsutils-linux\n' in bootstrap
        assert 'compression=lz4' in bootstrap
        assert 'mj-ec2-create-pool -m legacy mjebs "$ebs_disk"' in bootstrap
        assert 'mjebs /mnt/ebs zfs defaults,x-systemd.requires=zfs-import.target 0 0' in bootstrap
        assert 'options zfs zfs_bclone_enabled=1 zfs_bclone_wait_dirty=1' in bootstrap
        assert '/mnt/ebs/tmp /tmp none bind,x-systemd.requires-mounts-for=/mnt/ebs 0 0' in bootstrap
        assert '/mnt/ebs/ubuntu /home/ubuntu none bind,x-systemd.requires-mounts-for=/mnt/ebs 0 0' in bootstrap
        assert 'RequiresMountsFor=/mnt/ebs /home/ubuntu /tmp' in bootstrap
        assert bootstrap.index('mountpoint -q /home/ubuntu || mount /home/ubuntu') < bootstrap.index('/home/ubuntu/.config/mbx/config.toml')
        assert bootstrap.index('/home/ubuntu/.config/containers/storage.conf') < bootstrap.index('systemctl start user@1000.service')
        assert '/etc/sysctl.d/90-mj-limits.conf' in bootstrap
        for sysctl in ['fs.inotify.max_user_instances = 8192','fs.inotify.max_user_watches = 1048576','user.max_inotify_instances = 8192','kernel.keys.maxkeys = 4096','kernel.keys.maxbytes = 409600']:
            assert sysctl in bootstrap, sysctl
        assert bootstrap.index('cat > /etc/sysctl.d/90-mj-limits.conf') < bootstrap.index('sysctl --system')
    if (root/'fail-launch').exists(): sys.exit('An error occurred (InsufficientInstanceCapacity) when calling the RunInstances operation: capacity unavailable')
    tags = next(t['Tags'] for t in request['TagSpecifications'] if t['ResourceType']=='instance')
    assert next(t['Value'] for t in tags if t['Key']=='mj:operation') == request['ClientToken']
    instance = {'InstanceId':'i-test','State':{'Name':'running'},'Placement':request['Placement'],'InstanceType':request['InstanceType'],'ClientToken':request['ClientToken'],'PublicIpAddress':'192.0.2.1','Tags':tags}
    if 'InstanceMarketOptions' in request:
        instance['InstanceLifecycle'] = 'spot'
        instance['SpotInstanceRequestId'] = 'sir-test'
        (resources/'spot.json').write_text(json.dumps({'SpotInstanceRequestId':'sir-test','State':'active'}))
    state.write_text(json.dumps(instance))
    if (root/'lost-launch-response').exists(): sys.exit('connection lost after launch; InsufficientInstanceCapacity in unrelated diagnostic')
    response = {'Instances':[instance]}
elif op == 'allocate-address':
    response = {'AllocationId':'eipalloc-test','PublicIp':'192.0.2.7','Tags':request['TagSpecifications'][0]['Tags']}
    (resources/'address.json').write_text(json.dumps(response))
elif op == 'associate-address':
    address=json.loads((resources/'address.json').read_text());address['AssociationId']='eipassoc-test';address['InstanceId']=request['InstanceId'];(resources/'address.json').write_text(json.dumps(address))
elif op == 'describe-spot-instance-requests':
    response = {'SpotInstanceRequests':[json.loads((resources/'spot.json').read_text())] if (resources/'spot.json').exists() and not (root/'hide-spot').exists() else []}
elif op == 'cancel-spot-instance-requests':
    assert request['SpotInstanceRequestIds'] == ['sir-test']
    (resources/'spot.json').unlink(missing_ok=True)
elif op == 'describe-addresses':
    response={'Addresses':[json.loads((resources/'address.json').read_text())] if (resources/'address.json').exists() else []}
elif op == 'disassociate-address':
    address=json.loads((resources/'address.json').read_text());address.pop('AssociationId');address.pop('InstanceId',None);(resources/'address.json').write_text(json.dumps(address))
elif op == 'release-address': (resources/'address.json').unlink()
elif op == 'terminate-instances':
    if (root/'fail-terminate').exists(): sys.exit('termination refused')
    assert request['InstanceIds'] == ['i-test']
    instance = json.loads(state.read_text()); instance['State']['Name']='terminated'; state.write_text(json.dumps(instance))
elif op == 'describe-security-groups':
    assert any(f['Name']=='tag:mj:operation' for f in request['Filters'])
    response = {'SecurityGroups':[json.loads((resources/'group.json').read_text())] if (resources/'group.json').exists() else []}
elif op == 'describe-key-pairs':
    assert any(f['Name']=='tag:mj:operation' for f in request['Filters'])
    response = {'KeyPairs':[json.loads((resources/'key.json').read_text())] if (resources/'key.json').exists() else []}
elif op == 'delete-security-group':
    if (root/'fail-group-delete').exists(): sys.exit('An error occurred (DependencyViolation) when calling the DeleteSecurityGroup operation: in use')
    (resources/'group.json').unlink()
elif op == 'delete-key-pair': (resources/'key.json').unlink()
elif op not in ('authorize-security-group-ingress','wait instance-running','wait instance-terminated'):
    sys.exit('unexpected AWS operation: '+op)
print(json.dumps(response))
`

const ec2PodmanFixture = `import json, os, pathlib, sys
root = pathlib.Path(__file__).parent
def locked_elsewhere(path):
    # Another process holds the lock mj takes: flock on Unix, and on Windows
    # LockFileEx over the whole file, which any byte range conflicts with.
    with path.open('ab') as handle:
        if os.name == 'nt':
            import msvcrt
            handle.seek(0)
            try:
                msvcrt.locking(handle.fileno(), msvcrt.LK_NBLCK, 1)
            except OSError:
                return True
            handle.seek(0)
            msvcrt.locking(handle.fileno(), msvcrt.LK_UNLCK, 1)
            return False
        import fcntl
        try:
            fcntl.flock(handle, fcntl.LOCK_EX | fcntl.LOCK_NB)
        except BlockingIOError:
            return True
        return False
args = sys.argv[1:]
if args == ['info', '--format', '{{.Host.Security.Rootless}}:{{.Store.GraphDriverName}}']:
    print('true:overlay')
elif args[:2] == ['image', 'inspect']:
    if not (root/'image-ready').exists(): sys.exit(125)
    print('sha256:downloaded-image')
elif args == ['image', 'prune', '-f']:
    pass
elif args and args[0] == 'pull':
    if (root.parent/'parallel-podman').exists():
        import time
        home = pathlib.Path(os.environ['HOME'])
        (home/'pull-started').touch()
        for attempt in range(500):
            if (home/'worker-started').exists(): break
            time.sleep(0.01)
        else: sys.exit('worker prestaging did not overlap the image pull')
    config = pathlib.Path(os.environ['MJ_CONFIG_DIR'])/'config.toml'
    assert config.exists() and 'builder' in config.read_text(), 'host must be registered before preloading'
    # Hard-won: c66e5f4: a slow preload held the operation lock and blocked destroy.
    if locked_elsewhere(config.parent/'ec2'/'locks'/'builder.lock'):
        sys.exit('preload held the operation lock')
    locks = list((pathlib.Path(os.environ['MJ_DATA_DIR'])/'image-pulls').glob('*.lock'))
    assert len(locks) == 1, 'preload must use the shared mj image gate'
    if not locked_elsewhere(locks[0]):
        sys.exit('preload did not hold the cross-process image gate')
    (root/'image-pull-args').write_text(json.dumps(args))
    if (root/'fail-image-pull').exists():
        sys.stderr.write('download progress\n' * 5000 + 'registry refused the image download\n')
        sys.exit(1)
    (root/'image-ready').write_text('ready')
    print('sha256:downloaded-image')
else:
    sys.exit('unexpected Podman command: '+repr(args))
`

// ec2AWSHTTPFixture handles one AWS query or JSON request for the loopback server.
const ec2AWSHTTPFixture = `import contextlib, io, json, pathlib, re, sys
from urllib.parse import parse_qs
from xml.etree.ElementTree import Element, SubElement, tostring
root = pathlib.Path(sys.argv[1])
logic = compile((root/'aws-behavior.py').read_text(), 'aws-behavior.py', 'exec')
list_names = {'Filter':'Filters', 'Value':'Values', 'InstanceId':'InstanceIds', 'Owner':'Owners', 'TagSpecification':'TagSpecifications', 'Tag':'Tags', 'BlockDeviceMapping':'BlockDeviceMappings', 'SecurityGroupId':'SecurityGroupIds', 'SpotInstanceRequestId':'SpotInstanceRequestIds', 'AllocationId':'AllocationIds'}
xml_names = {'PublicIpAddress':'ipAddress', 'Reservations':'reservationSet', 'Instances':'instancesSet', 'State':'instanceState', 'Tags':'tagSet', 'AvailabilityZones':'availabilityZoneInfo', 'InstanceTypeOfferings':'instanceTypeOfferingSet', 'InstanceTypes':'instanceTypeSet', 'Subnets':'subnetSet', 'Images':'imagesSet', 'SpotInstanceRequests':'spotInstanceRequestSet', 'Addresses':'addressesSet', 'SecurityGroups':'securityGroupInfo', 'KeyPairs':'keySet', 'Roles':'Roles'}
number_names = {'MinCount', 'MaxCount', 'VolumeSize', 'Throughput', 'Iops', 'FromPort', 'ToPort', 'HttpPutResponseHopLimit'}
bool_names = {'Encrypted', 'DeleteOnTermination', 'Enabled'}
def decode_query(data):
    result = {}
    for key, values in parse_qs(data, keep_blank_values=True).items():
        if key in ('Action', 'Version'): continue
        parts = key.split('.')
        current = result
        for index, part in enumerate(parts):
            if part == 'member': continue
            last = index == len(parts)-1
            if part.isdigit():
                n = int(part)-1
                while len(current) <= n: current.append(None)
                if last: current[n] = values[0]
                else:
                    if current[n] is None: current[n] = {}
                    current = current[n]
                continue
            nextpart = parts[index+1] if not last else ''
            islist = nextpart.isdigit() or nextpart == 'member'
            name = list_names.get(part, part) if islist else part
            if last:
                value = values[0]
                if name in number_names: value = int(value)
                if name in bool_names: value = value == 'true'
                current[name] = value
            else:
                if name not in current: current[name] = [] if islist else {}
                current = current[name]
    return result
def xml_value(parent, key, value, iam=False):
    name = key if iam else ('state' if key == 'State' and isinstance(value, str) else xml_names.get(key, key[0].lower()+key[1:]))
    node = SubElement(parent, name)
    if isinstance(value, dict):
        for k, v in value.items(): xml_value(node, k, v, iam)
    elif isinstance(value, list):
        for item in value:
            child = SubElement(node, 'member' if iam else 'item')
            if isinstance(item, dict):
                for k, v in item.items(): xml_value(child, k, v, iam)
            else: child.text = str(item)
    else: node.text = str(value).lower() if isinstance(value, bool) else str(value)
def handle_request(payload, headers):
        target = headers.get('X-Amz-Target', '')
        authorization = headers.get('Authorization', '')
        match = re.search(r'Credential=[^/]+/[^/]+/([^/]+)/([^/]+)/aws4_request', authorization)
        assert match and 'Credential=fixture/' in authorization, authorization
        region, service = match.groups()
        assert service in ('ec2', 'iam', 'sts', 'ssm'), service
        if target:
            action = target.split('.')[-1]
            request = json.loads(payload)
        else:
            action = parse_qs(payload)['Action'][0]
            request = decode_query(payload)
        op = re.sub(r'(?<!^)(?=[A-Z])', '-', action).lower()
        args = [service, op, '--region', region]
        with (root/'calls').open('a') as out:
            out.write(json.dumps({'operation':op,'request':request,'args':args})+'\n')
        resources = root/region if (root/'multi-region').exists() else root
        resources.mkdir(exist_ok=True)
        if not (root/'multi-region').exists(): assert region == 'us-east-1'
        output = io.StringIO()
        try:
            with contextlib.redirect_stdout(output):
                exec(logic, {'root':root, 'resources':resources, 'region':region, 'service':service, 'op':op, 'request':request, 'json':json, 'sys':sys})
            response = json.loads(output.getvalue())
        except SystemExit as error:
            message = str(error)
            m = re.search(r'An error occurred \(([^)]+)\).*?: (.*)', message)
            code, message = m.groups() if m else ('InternalError', message)
            if 'connection lost after launch' in message:
                return {'close':True}
            status = 400
            if target:
                body = json.dumps({'__type':code, 'message':message}).encode()
                content_type = 'application/x-amz-json-1.1'
            else:
                error_node = Element('Response' if service in ('iam','sts') else 'Response')
                errors = SubElement(error_node, 'Errors')
                item = SubElement(errors, 'Error')
                SubElement(item, 'Code').text = code
                SubElement(item, 'Message').text = message
                body = tostring(error_node)
                content_type = 'text/xml'
            return {'status':status, 'content_type':content_type, 'body':body.decode()}
        status = 200
        if target:
            body = json.dumps(response).encode()
            content_type = 'application/x-amz-json-1.1'
        else:
            outer = Element(action+'Response')
            parent = SubElement(outer, action+'Result') if service in ('iam','sts') else outer
            for key, value in response.items():
                if key != 'Padding': xml_value(parent, key, value, service in ('iam','sts'))
            body = tostring(outer)
            content_type = 'text/xml'
        return {'status':status, 'content_type':content_type, 'body':body.decode()}
input_data = json.load(sys.stdin)
print(json.dumps(handle_request(input_data['body'], input_data['headers'])))
`
